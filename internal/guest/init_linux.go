//go:build linux

package guest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/guest/agent"
	"prison/internal/guest/egress"
	"prison/internal/guest/machineboot"
	"prison/internal/guest/procrun"
	"prison/internal/machine"
)

const (
	sudoersPath   = "/etc/sudoers.d/prison"
	shimDirectory = "/home/dev/.prison/bin"
)

// childStopTimeout stays below the host stop timeout so that `PowerOff` will
// sync the workspace.
const childStopTimeout = 10 * time.Second

type containerNetOptions struct {
	gatewayPorts    []int
	brokerVsockPort int
}

type childSupervisor struct {
	name        string
	child       *exec.Cmd
	start       func() (*exec.Cmd, error)
	ready       <-chan struct{}
	fatal       <-chan error
	runner      *procrun.Runner
	signals     <-chan os.Signal
	stopTimeout time.Duration
	logger      *log.Logger
}

func runInit(arguments []string, logger *log.Logger) int {
	if len(arguments) > 0 && arguments[0] == machineboot.MachineFlag {
		if err := machineboot.MaybeSwitchInitramfsRoot(); err != nil {
			logger.Printf("initramfs switch_root: %v", err)
			machineboot.PowerOff(nil, logger)
			return 1
		}
	}
	// Subscribe before any fork so that no `SIGCHLD` is lost.
	signals := make(chan os.Signal, 64)
	signal.Notify(signals, unix.SIGCHLD, unix.SIGTERM, unix.SIGINT)
	runner := &procrun.Runner{}
	if len(arguments) > 0 && arguments[0] == machineboot.MachineFlag {
		code, mountedDisks := runMachineInit(runner, signals, logger)
		machineboot.PowerOff(mountedDisks, logger)
		return code
	}
	return runContainerInit(arguments, containerNetOptions{}, runner, signals,
		logger)
}

func runMachineInit(runner *procrun.Runner, signals chan os.Signal,
	logger *log.Logger) (int, []machine.Disk) {
	config, mountedDisks, err := machineboot.Boot(runner, logger)
	if err != nil {
		logger.Printf("%v", err)
		return 1, mountedDisks
	}
	var gatewayPorts []int
	if config.NFSServer != "" && len(config.Mounts) > 0 {
		gatewayPorts = append(gatewayPorts, machine.NFSPort)
	}
	stop := func() { _ = unix.Kill(os.Getpid(), unix.SIGTERM) }
	closeAgent, err := agent.Serve(runner, logger, stop)
	if err != nil {
		logger.Printf("%v", err)
		return 1, mountedDisks
	}
	defer closeAgent()
	if config.DisableFirewall {
		return runBuilderInit(config.Command, runner, signals, logger),
			mountedDisks
	}
	return runContainerInit(config.Command, containerNetOptions{
		gatewayPorts:    gatewayPorts,
		brokerVsockPort: config.BrokerVsockPort,
	}, runner, signals, logger), mountedDisks
}

// runBuilderInit supervises the root startup command of the dedicated image
// builder microVM, which runs BuildKit over NAT without a broker token.
func runBuilderInit(command []string, runner *procrun.Runner,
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
	return waitChildLoop(childSupervisor{
		name:        fmt.Sprintf("%q", command),
		child:       child,
		runner:      runner,
		signals:     signals,
		stopTimeout: childStopTimeout,
		logger:      logger,
	})
}

func runContainerInit(arguments []string, netOptions containerNetOptions,
	runner *procrun.Runner, signals chan os.Signal, logger *log.Logger) int {
	configuration, err := readInitConfiguration(arguments, os.LookupEnv)
	if err != nil {
		logger.Printf("%v", err)
		return 2
	}
	controller, err := egress.Setup(egress.SetupOptions{
		Token:           configuration.token,
		BrokerPort:      configuration.brokerPort,
		GatewayPorts:    netOptions.gatewayPorts,
		BrokerVsockPort: netOptions.brokerVsockPort,
		DialVsock:       agent.DialHostVsock,
		Runner:          runner,
		Logger:          logger,
	})
	if err != nil {
		logger.Printf("%v", err)
		return 1
	}
	dev := procrun.LookupDev()
	if err := prepareContainerBox(configuration, dev, runner, logger); err != nil {
		logger.Printf("%v", err)
		return 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	services, err := controller.Start(ctx)
	if err != nil {
		logger.Printf("%v", err)
		return 1
	}
	defer services.Close()
	return waitChildLoop(childSupervisor{
		name: fmt.Sprintf("%q", configuration.command),
		start: func() (*exec.Cmd, error) {
			return spawnAsDev(configuration.command, dev, os.Environ())
		},
		ready:       services.BrokerAnswered,
		fatal:       services.Fatal,
		runner:      runner,
		signals:     signals,
		stopTimeout: childStopTimeout,
		logger:      logger,
	})
}

func prepareContainerBox(configuration initConfiguration, dev procrun.Identity,
	runner *procrun.Runner, logger *log.Logger) error {
	_ = os.Chmod("/tmp", 0o777|os.ModeSticky)
	if err := configureSudoAt(sudoersPath, runner, configuration.sudo); err != nil {
		logger.Printf("sudo: %v", err)
	}
	for _, path := range configuration.persistPaths {
		for _, owned := range append([]string{path},
			parentsUnderHome(dev.Home, path)...) {
			if err := procrun.EnsureOwner(owned, dev); err != nil {
				logger.Printf("persist: %v", err)
			}
		}
	}
	for _, file := range configuration.readOnlyFiles {
		if err := mountReadOnly(file); err != nil {
			return err
		}
	}
	// Later commands must not undo the read-only mounts.
	if err := unix.Prctl(unix.PR_CAPBSET_DROP, unix.CAP_SYS_ADMIN,
		0, 0, 0); err != nil {
		return fmt.Errorf("cannot drop CAP_SYS_ADMIN: %w", err)
	}
	if err := installShimsAt(shimDirectory, dev); err != nil {
		logger.Printf("shims: %v", err)
	}
	return nil
}

func waitChildLoop(supervisor childSupervisor) int {
	child := supervisor.child
	ready := supervisor.ready
	fatal := supervisor.fatal
	timeout := supervisor.stopTimeout
	if timeout <= 0 {
		timeout = childStopTimeout
	}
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
			forceKillTimer = time.NewTimer(timeout)
			forceKill = forceKillTimer.C
		}
	}
	for {
		select {
		case <-ready:
			ready = nil
			started, err := supervisor.start()
			if err != nil {
				supervisor.logger.Printf("cannot start %s: %v",
					supervisor.name, err)
				return 1
			}
			child = started
		case received := <-supervisor.signals:
			unixSignal, _ := received.(syscall.Signal)
			if unixSignal == unix.SIGCHLD {
				childPID := 0
				if child != nil {
					childPID = child.Process.Pid
				}
				if code, done := supervisor.runner.ReapChildren(childPID); done {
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
				supervisor.logger.Printf("cannot forward %s: %v",
					received, err)
			}
			if unixSignal == unix.SIGTERM {
				startForceKill()
			}
		case <-forceKill:
			forceKill = nil
			if err := child.Process.Kill(); err != nil {
				supervisor.logger.Printf("cannot kill %s: %v",
					supervisor.name, err)
			}
		case err := <-fatal:
			fatal = nil
			supervisor.logger.Printf("stopping the box: %v", err)
			if child == nil {
				return 1
			}
			fatalExit = true
			if err := child.Process.Signal(unix.SIGTERM); err != nil {
				supervisor.logger.Printf("cannot forward %s: %v",
					unix.SIGTERM, err)
				return 1
			}
			startForceKill()
		}
	}
}

// spawnAsDev starts the command as `dev`. Callers must not call `Wait`
// because the reaper collects the exit status.
func spawnAsDev(command []string, dev procrun.Identity,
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
			Uid:    uint32(dev.UID),
			Gid:    uint32(dev.GID),
			Groups: []uint32{},
		},
	}
	if err := child.Start(); err != nil {
		return nil, err
	}
	return child, nil
}

func configureSudoAt(path string, runner *procrun.Runner, enabled bool) error {
	if !enabled {
		if err := os.Remove(path); err != nil &&
			!errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	rule := procrun.DevUserName + " ALL=(ALL) NOPASSWD: ALL\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(rule), 0o440); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o440); err != nil {
		return err
	}
	if _, err := exec.LookPath("visudo"); err != nil {
		return nil
	}
	if _, err := runner.Run("visudo", "-cf", path); err != nil {
		_ = os.Remove(path)
		return errors.New("the sudo rule is not valid")
	}
	return nil
}

func installShimsAt(directory string, dev procrun.Identity) error {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	for _, dir := range []string{filepath.Dir(directory), directory} {
		if err := os.Chown(dir, dev.UID, dev.GID); err != nil {
			return err
		}
	}
	for _, name := range []string{"prison-sign", "prison-ssh-sign"} {
		link := filepath.Join(directory, name)
		if err := os.Remove(link); err != nil &&
			!errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Symlink(machine.GuestBinary, link); err != nil {
			return err
		}
		if err := os.Lchown(link, dev.UID, dev.GID); err != nil {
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
