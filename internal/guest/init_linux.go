//go:build linux

package guest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/broker/protocol"
	"prison/internal/machine"
)

const sudoersPath = "/etc/sudoers.d/prison"

// childStopTimeout stays below the host stop timeout so that `powerOff` will
// sync the workspace.
const childStopTimeout = 10 * time.Second

type containerNetOptions struct {
	gatewayPorts    []int
	brokerVsockPort int
}

func runInit(arguments []string, logger *log.Logger) int {
	if len(arguments) > 0 && arguments[0] == machineFlag {
		if err := maybeSwitchInitramfsRoot(); err != nil {
			logger.Printf("initramfs switch_root: %v", err)
			powerOff(nil, logger)
			return 1
		}
	}
	// Subscribe before any fork so that no `SIGCHLD` is lost.
	signals := make(chan os.Signal, 64)
	signal.Notify(signals, unix.SIGCHLD, unix.SIGTERM, unix.SIGINT)
	runner := &commandRunner{}
	if len(arguments) > 0 && arguments[0] == machineFlag {
		code, mountedDisks := runMachineInit(runner, signals, logger)
		powerOff(mountedDisks, logger)
		return code
	}
	return runContainerInit(arguments, containerNetOptions{}, runner, signals,
		logger)
}

func runMachineInit(runner *commandRunner, signals chan os.Signal,
	logger *log.Logger) (int, []machine.Disk) {
	config, mountedDisks, err := bootMachine(runner, logger)
	if err != nil {
		logger.Printf("%v", err)
		return 1, mountedDisks
	}
	var gatewayPorts []int
	if config.NFSServer != "" && len(config.Mounts) > 0 {
		gatewayPorts = append(gatewayPorts, machine.NFSPort)
	}
	stop := func() { _ = unix.Kill(os.Getpid(), unix.SIGTERM) }
	closeAgent, err := serveAgent(runner, logger, stop)
	if err != nil {
		logger.Printf("%v", err)
		return 1, mountedDisks
	}
	defer closeAgent()
	if config.DisableFirewall {
		return runBuilderInit(config.Command, runner, signals, logger), mountedDisks
	}
	return runContainerInit(config.Command, containerNetOptions{
		gatewayPorts:    gatewayPorts,
		brokerVsockPort: config.BrokerVsockPort,
	}, runner, signals, logger), mountedDisks
}

// runBuilderInit supervises the root startup command of the dedicated image
// builder microVM, which runs BuildKit over NAT without a broker token.
func runBuilderInit(command []string, runner *commandRunner,
	signals <-chan os.Signal, logger *log.Logger) int {
	_ = os.Chmod("/tmp", 0o777|os.ModeSticky)
	child := exec.Command(command[0], command[1:]...)
	child.Stdin = os.Stdin
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	child.Env = os.Environ()
	if err := child.Start(); err != nil {
		logger.Printf("cannot start %q: %v", command, err)
		return 1
	}
	var forceKill <-chan time.Time
	for {
		select {
		case received := <-signals:
			unixSignal, _ := received.(syscall.Signal)
			if unixSignal == unix.SIGCHLD {
				if code, done := reapChildren(runner, child.Process.Pid); done {
					return code
				}
				continue
			}
			_ = child.Process.Signal(received)
			if unixSignal == unix.SIGTERM && forceKill == nil {
				forceKill = time.After(childStopTimeout)
			}
		case <-forceKill:
			forceKill = nil
			_ = child.Process.Kill()
		}
	}
}

func runContainerInit(arguments []string, netOptions containerNetOptions,
	runner *commandRunner, signals chan os.Signal, logger *log.Logger) int {
	configuration, err := readInitConfiguration(arguments, os.LookupEnv)
	if err != nil {
		logger.Printf("%v", err)
		return 2
	}

	var dialer *brokerDialer
	var firewall *firewallManager
	if netOptions.brokerVsockPort > 0 {
		firewall = newFirewallManager(runner, logger, true, netip.Addr{}, 0, nil)
		if err := firewall.installInitial(); err != nil {
			logger.Printf("cannot install the firewall: %v", err)
			return 1
		}
		if err := proveEgressClosed(); err != nil {
			logger.Printf("%v", err)
			return 1
		}
		logger.Printf("egress restricted to vsock port %d",
			netOptions.brokerVsockPort)
		vsockPort := netOptions.brokerVsockPort
		dialer = &brokerDialer{
			brokerAddress: fmt.Sprintf("vsock:%d", vsockPort),
			token:         configuration.token,
			timeout:       brokerDialTimeout,
			dial: func(ctx context.Context) (net.Conn, error) {
				return dialHostVsock(ctx, vsockPort, brokerDialTimeout)
			},
		}
	} else {
		gateway, err := defaultGateway(runner)
		if err != nil {
			logger.Printf("cannot find the default route: %v", err)
			return 1
		}
		firewall = newFirewallManager(runner, logger, false, gateway,
			configuration.brokerPort, netOptions.gatewayPorts)
		if err := firewall.installInitial(); err != nil {
			logger.Printf("cannot install the firewall: %v", err)
			return 1
		}
		if err := proveEgressClosed(); err != nil {
			logger.Printf("%v", err)
			return 1
		}
		logger.Printf("egress restricted to %s port %d", gateway,
			configuration.brokerPort)
		dialer = &brokerDialer{
			brokerAddress: net.JoinHostPort(gateway.String(),
				strconv.Itoa(configuration.brokerPort)),
			token:         configuration.token,
			timeout:       brokerDialTimeout,
			socketControl: bypassMarkControl,
		}
	}

	dev := lookupDevIdentity()
	_ = os.Chmod("/tmp", 0o777|os.ModeSticky)
	if err := configureSudo(runner, configuration.sudo); err != nil {
		logger.Printf("sudo: %v", err)
	}
	for _, path := range configuration.persistPaths {
		for _, owned := range append([]string{path},
			parentsUnderHome(dev.home, path)...) {
			if err := ownByDev(owned, dev); err != nil {
				logger.Printf("persist: %v", err)
			}
		}
	}
	for _, file := range configuration.readOnlyFiles {
		if err := mountReadOnly(file); err != nil {
			logger.Printf("%v", err)
			return 1
		}
	}
	// Later commands must not undo the read-only mounts.
	if err := unix.Prctl(unix.PR_CAPBSET_DROP, unix.CAP_SYS_ADMIN,
		0, 0, 0); err != nil {
		logger.Printf("cannot drop CAP_SYS_ADMIN: %v", err)
		return 1
	}
	if err := installShims(dev); err != nil {
		logger.Printf("shims: %v", err)
	}

	sentinels := newSentinelAllocator()
	allowList := newAllowListHolder()
	resolverConn, err := net.ListenPacket("udp4",
		net.JoinHostPort(resolverAddress, strconv.Itoa(resolverPort)))
	if err != nil {
		logger.Printf("resolver: %v", err)
		return 1
	}
	tunnelListener, err := net.Listen("tcp4",
		net.JoinHostPort("127.0.0.1", strconv.Itoa(tunnelPort)))
	if err != nil {
		logger.Printf("tunnel: %v", err)
		return 1
	}
	fatal := make(chan error, 5)
	nameServer := &resolver{sentinels: sentinels, allowList: allowList,
		logger: logger}
	go func() { fatal <- nameServer.serve(resolverConn) }()
	tunnelServer := &tunnel{
		sentinels:     sentinels,
		allowList:     allowList,
		dialer:        dialer,
		idleTimeout:   tunnelIdleTimeout,
		destinationOf: originalDestination,
		logger:        logger,
	}
	go func() { fatal <- tunnelServer.serve(tunnelListener) }()
	if tunnelListenerV6, err := net.Listen("tcp6",
		net.JoinHostPort("::1", strconv.Itoa(tunnelPort))); err == nil {
		go func() { fatal <- tunnelServer.serve(tunnelListenerV6) }()
	} else {
		logger.Printf("tunnel (ipv6): %v", err)
	}
	if firewall.tproxyEnabled() {
		udpServer := &udpTunnel{
			sentinels:   sentinels,
			allowList:   allowList,
			dialer:      dialer,
			idleTimeout: udpTunnelIdleTimeout,
			openReply:   openTransparentReply,
			logger:      logger,
		}
		udpListenerV4, err := listenTProxyUDP("udp4",
			net.JoinHostPort("127.0.0.1", strconv.Itoa(udpTunnelPort)))
		if err != nil {
			logger.Printf("udp-tunnel: %v", err)
			return 1
		}
		go func() { fatal <- udpServer.serveUDP(udpListenerV4) }()
		if udpListenerV6, err := listenTProxyUDP("udp6",
			net.JoinHostPort("::1", strconv.Itoa(udpTunnelPort))); err == nil {
			go func() { fatal <- udpServer.serveUDP(udpListenerV6) }()
		} else {
			logger.Printf("udp-tunnel (ipv6): %v", err)
		}
	}
	if err := os.WriteFile(resolvConfPath, []byte(resolvConfContent()),
		0o644); err != nil {
		logger.Printf("resolv.conf: %v", err)
		return 1
	}

	refresher := &brokerRefresher{
		client:            dialer.httpClient(0),
		baseURL:           "http://" + protocol.BrokerHost,
		allowList:         allowList,
		onAllowListChange: firewall.syncAllowList,
		certificates: &certificateInstaller{
			directory: certificateDirectory,
			runner:    runner,
			logger:    logger,
		},
		logger: logger,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	brokerAnswered := make(chan struct{})
	go refresher.run(ctx, brokerAnswered)

	return supervise(configuration.command, dev, runner, signals, fatal,
		brokerAnswered, logger)
}

func supervise(command []string, dev devIdentity, runner *commandRunner,
	signals <-chan os.Signal, fatal <-chan error,
	brokerAnswered <-chan struct{}, logger *log.Logger) int {
	var child *exec.Cmd
	var forceKillTimer *time.Timer
	var forceKill <-chan time.Time
	fatalExit := false
	defer func() {
		if forceKillTimer != nil {
			forceKillTimer.Stop()
		}
	}()
	startForceKill := func() {
		if forceKillTimer == nil {
			forceKillTimer = time.NewTimer(childStopTimeout)
			forceKill = forceKillTimer.C
		}
	}
	for {
		select {
		case <-brokerAnswered:
			brokerAnswered = nil
			started, err := spawnAsDev(command, dev, os.Environ())
			if err != nil {
				logger.Printf("cannot start %q: %v", command, err)
				return 1
			}
			child = started
		case received := <-signals:
			unixSignal, _ := received.(syscall.Signal)
			if unixSignal == unix.SIGCHLD {
				childPid := 0
				if child != nil {
					childPid = child.Process.Pid
				}
				if code, done := reapChildren(runner, childPid); done {
					if fatalExit {
						return 1
					}
					return code
				}
				continue
			}
			if child == nil {
				return 128 + int(unixSignal)
			}
			if err := child.Process.Signal(received); err != nil {
				logger.Printf("cannot forward %s: %v", received, err)
			}
			if unixSignal == unix.SIGTERM {
				startForceKill()
			}
		case <-forceKill:
			forceKill = nil
			if err := child.Process.Kill(); err != nil {
				logger.Printf("cannot kill %q: %v", command, err)
			}
		case err := <-fatal:
			fatal = nil
			logger.Printf("stopping the box: %v", err)
			if child == nil {
				return 1
			}
			fatalExit = true
			if err := child.Process.Signal(unix.SIGTERM); err != nil {
				logger.Printf("cannot forward %s: %v", unix.SIGTERM, err)
				return 1
			}
			startForceKill()
		}
	}
}

// spawnAsDev starts the command as `dev`. Callers must not call `Wait`
// because the reaper collects the exit status.
func spawnAsDev(command []string, dev devIdentity,
	environment []string) (*exec.Cmd, error) {
	child := exec.Command(command[0], command[1:]...)
	child.Stdin = os.Stdin
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	child.Env = childEnvironment(environment, dev)
	// An empty `Groups` clears the supplementary groups. A nil value keeps
	// the groups of root.
	child.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{
			Uid:    uint32(dev.uid),
			Gid:    uint32(dev.gid),
			Groups: []uint32{},
		},
	}
	if err := child.Start(); err != nil {
		return nil, err
	}
	return child, nil
}

func reapChildren(runner *commandRunner, mainPid int) (int, bool) {
	code, done := 0, false
	runner.exclusively(func() {
		for {
			var status unix.WaitStatus
			pid, err := unix.Wait4(-1, &status, unix.WNOHANG, nil)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil || pid <= 0 {
				return
			}
			if pid == mainPid {
				code, done = exitCode(status), true
			}
			runner.deliverExit(pid, exitCode(status))
		}
	})
	return code, done
}

func exitCode(status unix.WaitStatus) int {
	if status.Exited() {
		return status.ExitStatus()
	}
	if status.Signaled() {
		return 128 + int(status.Signal())
	}
	return 1
}

func configureSudo(runner *commandRunner, enabled bool) error {
	if !enabled {
		if err := os.Remove(sudoersPath); err != nil &&
			!errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	rule := devUserName + " ALL=(ALL) NOPASSWD: ALL\n"
	if err := os.MkdirAll(filepath.Dir(sudoersPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(sudoersPath, []byte(rule), 0o440); err != nil {
		return err
	}
	if err := os.Chmod(sudoersPath, 0o440); err != nil {
		return err
	}
	if _, err := exec.LookPath("visudo"); err != nil {
		return nil
	}
	if _, err := runner.run("visudo", "-cf", sudoersPath); err != nil {
		_ = os.Remove(sudoersPath)
		return errors.New("the sudo rule is not valid")
	}
	return nil
}

func installShims(dev devIdentity) error {
	if err := os.MkdirAll(shimDirectory, 0o755); err != nil {
		return err
	}
	for _, directory := range []string{filepath.Dir(shimDirectory),
		shimDirectory} {
		if err := os.Chown(directory, dev.uid, dev.gid); err != nil {
			return err
		}
	}
	for _, name := range []string{"prison-sign", "prison-ssh-sign"} {
		link := filepath.Join(shimDirectory, name)
		if err := os.Remove(link); err != nil &&
			!errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Symlink(machine.GuestBinary, link); err != nil {
			return err
		}
		if err := os.Lchown(link, dev.uid, dev.gid); err != nil {
			return err
		}
	}
	return nil
}

// mountReadOnly binds the file over itself because the isolators can mount
// only directories.
func mountReadOnly(file string) error {
	information, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !information.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", file)
	}
	if err := unix.Mount(file, file, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("cannot bind %s: %w", file, err)
	}
	err = unix.Mount("", file, "",
		unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY, "")
	if err != nil {
		return fmt.Errorf("cannot make %s read-only: %w", file, err)
	}
	return nil
}

// ownByDev skips a path that `dev` owns because `chown` fails on an NFS
// share, where the files belong to the host user.
func ownByDev(path string, dev devIdentity) error {
	var status unix.Stat_t
	if err := unix.Stat(path, &status); err != nil {
		return err
	}
	if int(status.Uid) == dev.uid && int(status.Gid) == dev.gid {
		return nil
	}
	return os.Chown(path, dev.uid, dev.gid)
}
