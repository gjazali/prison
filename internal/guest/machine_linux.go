//go:build linux

package guest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/machine"
	"prison/internal/splice"
)

const machineFlag = "--machine"

type kernelMount struct {
	source, target, filesystem, options string
	flags                               uintptr
}

const (
	noDevices    = unix.MS_NOSUID | unix.MS_NODEV
	noExecutable = noDevices | unix.MS_NOEXEC
)

// machineMounts are the mounts that a container runtime makes. In a
// microVM, `prison-guest` makes them as PID 1.
var machineMounts = []kernelMount{
	{"proc", "/proc", "proc", "", noExecutable},
	{"sysfs", "/sys", "sysfs", "", noExecutable},
	{"devtmpfs", "/dev", "devtmpfs", "mode=0755", unix.MS_NOSUID},
	{"devpts", "/dev/pts", "devpts", "gid=5,mode=0620,ptmxmode=0666",
		unix.MS_NOSUID | unix.MS_NOEXEC},
	{"tmpfs", "/dev/shm", "tmpfs", "mode=1777", noDevices},
	{"tmpfs", "/run", "tmpfs", "mode=0755", noDevices},
	{"tmpfs", "/tmp", "tmpfs", "mode=1777", noDevices},
	{"cgroup2", "/sys/fs/cgroup", "cgroup2", "", noExecutable},
}

func bootMachine(runner *commandRunner,
	logger *log.Logger) (machine.Config, []machine.Disk, error) {
	config, err := prepareMachine(runner, logger)
	if err != nil {
		return config, nil, err
	}
	mountedDisks, err := mountDisks(config.Disks, runner, logger)
	if err != nil {
		return config, mountedDisks, err
	}
	if err := mountShares(config); err != nil {
		return config, mountedDisks, err
	}
	return config, mountedDisks, nil
}

func isStandardMachineMount(target string) bool {
	for _, mount := range machineMounts {
		if mount.target == target {
			return true
		}
	}
	return false
}

func ensureStandardDevSymlinks() {
	for _, link := range []struct{ path, target string }{
		{"/dev/fd", "/proc/self/fd"},
		{"/dev/stdin", "/proc/self/fd/0"},
		{"/dev/stdout", "/proc/self/fd/1"},
		{"/dev/stderr", "/proc/self/fd/2"},
	} {
		if _, err := os.Lstat(link.path); errors.Is(err, os.ErrNotExist) {
			_ = os.Symlink(link.target, link.path)
		}
	}
}

// raiseOpenFileLimit lifts PID 1 above the Linux kernel's 1024/4096 initial
// RLIMIT_NOFILE defaults so builds and language toolchains inside microVMs do
// not exhaust file descriptors.
func raiseOpenFileLimit() {
	const (
		softNoFile = 65536
		hardNoFile = 524288
	)
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{
		Cur: softNoFile,
		Max: hardNoFile,
	}); err != nil {
		_ = unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{
			Cur: softNoFile,
			Max: softNoFile,
		})
	}
}

func prepareMachine(runner *commandRunner,
	logger *log.Logger) (machine.Config, error) {
	var none machine.Config
	raiseOpenFileLimit()
	for _, mount := range machineMounts {
		if err := os.MkdirAll(mount.target, 0o755); err != nil {
			return none, fmt.Errorf("cannot create %s: %w", mount.target, err)
		}
		err := unix.Mount(mount.source, mount.target, mount.filesystem,
			mount.flags, mount.options)
		if err != nil && !errors.Is(err, unix.EBUSY) {
			return none, fmt.Errorf("cannot mount %s: %w", mount.target, err)
		}
	}
	ensureStandardDevSymlinks()
	disk, err := os.ReadFile(machine.ConfigDevice)
	if err != nil {
		return none, fmt.Errorf("cannot read %s: %w", machine.ConfigDevice, err)
	}
	config, err := machine.DecodeConfig(disk)
	if err != nil {
		return none, err
	}
	for _, target := range config.Tmpfs {
		if target == "" || isStandardMachineMount(target) {
			continue
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			return none, fmt.Errorf("cannot create tmpfs %s: %w", target, err)
		}
		if err := unix.Mount("tmpfs", target, "tmpfs", noDevices, "mode=1777"); err != nil {
			return none, fmt.Errorf("cannot mount tmpfs %s: %w", target, err)
		}
	}
	for _, assignment := range config.Environment {
		name, value, found := strings.Cut(assignment, "=")
		if found {
			os.Setenv(name, value)
		}
	}
	if os.Getenv("PATH") == "" {
		os.Setenv("PATH",
			"/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	if config.Hostname != "" {
		if err := unix.Sethostname([]byte(config.Hostname)); err != nil {
			return none, fmt.Errorf("cannot set the hostname: %w", err)
		}
		if err := writeHostsFile(config.Hostname); err != nil {
			logger.Printf("hosts: %v", err)
		}
	}
	if _, err := runner.run("ip", "link", "set", "lo", "up"); err != nil {
		return none, fmt.Errorf("cannot bring up the loopback: %w", err)
	}
	if len(config.Command) == 0 {
		return none, errors.New("the configuration disk has no command")
	}
	return config, nil
}

// mountShares mounts the shares in order so that a nested target is
// inside its parent.
func mountShares(config machine.Config) error {
	for _, share := range config.Mounts {
		if err := os.MkdirAll(share.Target, 0o755); err != nil {
			return fmt.Errorf("cannot create %s: %w", share.Target, err)
		}
		var flags uintptr = unix.MS_NOSUID | unix.MS_NODEV
		if share.ReadOnly {
			flags |= unix.MS_RDONLY
		}
		if share.Tag != "" {
			if err := unix.Mount(share.Tag, share.Target, "virtiofs", flags, ""); err != nil {
				return fmt.Errorf("cannot mount virtiofs %s on %s: %w",
					share.Tag, share.Target, err)
			}
			continue
		}
		options := fmt.Sprintf("vers=4.2,proto=tcp,port=%d,addr=%s,hard",
			machine.NFSPort, config.NFSServer)
		source := config.NFSServer + ":" + share.Source
		err := unix.Mount(source, share.Target, "nfs4", flags, options)
		if err != nil {
			return fmt.Errorf("cannot mount %s on %s: %w", source,
				share.Target, err)
		}
	}
	return nil
}

func writeHostsFile(hostname string) error {
	content := "127.0.0.1 localhost\n::1 localhost\n127.0.1.1 " +
		hostname + "\n"
	return os.WriteFile("/etc/hosts", []byte(content), 0o644)
}

// powerOff ends the microVM because Firecracker exits when the guest
// powers off.
func powerOff(mountedDisks []machine.Disk, logger *log.Logger) {
	if len(mountedDisks) > 0 {
		terminateRemainingProcesses()
		_ = unix.Chdir("/")
		for _, disk := range mountedDisks {
			if !disk.ReadOnly {
				trimMount(disk.Target)
			}
		}
		unix.Sync()
		for index := len(mountedDisks) - 1; index >= 0; index-- {
			unmountDisk(mountedDisks[index].Target, logger)
		}
	}
	unix.Sync()
	if err := unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF); err != nil {
		logger.Printf("power off: %v", err)
	}
}

const (
	maxAgentRequestBytes = 1 << 16
	agentRequestTimeout  = 10 * time.Second
	maxAgentConnections  = 256
)

// serveAgent does not authenticate requests because only the host can
// connect to a guest vsock port.
func serveAgent(runner *commandRunner, logger *log.Logger,
	shutdown func()) (func(), error) {
	listener, err := unix.Socket(unix.AF_VSOCK,
		unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot create the agent socket: %w", err)
	}
	address := &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY,
		Port: machine.AgentPort}
	if err := unix.Bind(listener, address); err != nil {
		unix.Close(listener)
		return nil, fmt.Errorf("cannot bind the agent port: %w", err)
	}
	if err := unix.Listen(listener, 16); err != nil {
		unix.Close(listener)
		return nil, fmt.Errorf("cannot listen on the agent port: %w", err)
	}
	var closing atomic.Bool
	closed := make(chan struct{})
	closeAgent := func() {
		if closing.CompareAndSwap(false, true) {
			close(closed)
			_ = unix.Shutdown(listener, unix.SHUT_RDWR)
			_ = unix.Close(listener)
		}
	}
	slots := make(chan struct{}, maxAgentConnections)
	go func() {
		for {
			select {
			case slots <- struct{}{}:
			case <-closed:
				return
			}
			connection, _, err := unix.Accept4(listener,
				unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
			if errors.Is(err, unix.EINTR) {
				<-slots
				continue
			}
			if err != nil {
				<-slots
				if !closing.Load() {
					logger.Printf("agent: %v", err)
				}
				return
			}
			go func(fd int) {
				defer func() { <-slots }()
				handleAgentConnection(os.NewFile(uintptr(fd), "vsock"),
					runner, logger, shutdown)
			}(connection)
		}
	}()
	return closeAgent, nil
}

func readRequestLine(reader *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		if err == nil {
			fragment = fragment[:len(fragment)-1]
			if len(line)+len(fragment) > maxAgentRequestBytes {
				return nil, errors.New("the request line is too long")
			}
			return append(line, fragment...), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			if len(line)+len(fragment) > maxAgentRequestBytes {
				return nil, errors.New("the request line is too long")
			}
			line = append(line, fragment...)
			continue
		}
		return nil, err
	}
}

func handleAgentConnection(connection *os.File, runner *commandRunner,
	logger *log.Logger, shutdown func()) {
	defer connection.Close()
	reader := bufio.NewReaderSize(connection, 4096)
	_ = connection.SetReadDeadline(time.Now().Add(agentRequestTimeout))
	line, err := readRequestLine(reader)
	_ = connection.SetReadDeadline(time.Time{})
	if err != nil {
		return
	}
	var request machine.Request
	response := machine.Response{}
	if err := json.Unmarshal(line, &request); err != nil {
		response.Error = "the request is not valid JSON"
	}
	switch request.Operation {
	case machine.OperationExec:
		if request.Exec != nil && len(request.Exec.Command) > 0 {
			serveExec(connection, reader, runner, *request.Exec, logger)
			return
		}
		response.Error = "the exec request has no command"
	case machine.OperationForward:
		if request.Forward != nil && request.Forward.Port >= 1 &&
			request.Forward.Port <= 65535 {
			serveForward(connection, reader, *request.Forward, logger)
			return
		}
		response.Error = "the forward request has no valid port"
	case machine.OperationPing:
	case machine.OperationShutdown:
		defer shutdown()
	default:
		if response.Error == "" {
			response.Error = fmt.Sprintf("unknown operation %q",
				request.Operation)
		}
	}
	answer, _ := json.Marshal(response)
	_ = connection.SetWriteDeadline(time.Now().Add(agentRequestTimeout))
	if _, err := connection.Write(append(answer, '\n')); err != nil {
		logger.Printf("agent: %v", err)
	}
}

func serveForward(connection *os.File, reader *bufio.Reader,
	request machine.ForwardRequest, logger *log.Logger) {
	targetAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(request.Port))
	target, err := net.DialTimeout("tcp4", targetAddr, 5*time.Second)
	if err != nil {
		answer, _ := json.Marshal(machine.Response{Error: err.Error()})
		_ = connection.SetWriteDeadline(time.Now().Add(agentRequestTimeout))
		if _, writeErr := connection.Write(append(answer, '\n')); writeErr != nil {
			logger.Printf("agent forward: %v", writeErr)
		}
		return
	}
	answer, _ := json.Marshal(machine.Response{})
	_ = connection.SetWriteDeadline(time.Now().Add(agentRequestTimeout))
	if _, err := connection.Write(append(answer, '\n')); err != nil {
		target.Close()
		logger.Printf("agent forward: %v", err)
		return
	}
	_ = connection.SetWriteDeadline(time.Time{})
	splice.Streams(&vsockConn{file: connection, reader: reader,
		port: machine.AgentPort}, target, tunnelIdleTimeout)
}

type vsockAddr struct {
	cid  uint32
	port uint32
}

func (a vsockAddr) Network() string { return "vsock" }
func (a vsockAddr) String() string {
	return fmt.Sprintf("vsock(%d:%d)", a.cid, a.port)
}

// vsockConn wraps a non-blocking AF_VSOCK `*os.File` as a `net.Conn` without
// calling `net.FileConn` (which rejects AF_VSOCK) or `file.Fd()` (which clears
// O_NONBLOCK and breaks Go's runtime netpoller deadlines).
type vsockConn struct {
	file   *os.File
	reader *bufio.Reader
	port   int
}

func (c *vsockConn) Read(b []byte) (int, error) {
	if c.reader != nil {
		if c.reader.Buffered() > 0 {
			return c.reader.Read(b)
		}
		c.reader = nil
	}
	return c.file.Read(b)
}
func (c *vsockConn) Write(b []byte) (int, error) { return c.file.Write(b) }
func (c *vsockConn) Close() error                { return c.file.Close() }
func (c *vsockConn) LocalAddr() net.Addr         { return vsockAddr{cid: unix.VMADDR_CID_ANY} }
func (c *vsockConn) RemoteAddr() net.Addr {
	return vsockAddr{cid: unix.VMADDR_CID_HOST, port: uint32(c.port)}
}
func (c *vsockConn) SetDeadline(t time.Time) error      { return c.file.SetDeadline(t) }
func (c *vsockConn) SetReadDeadline(t time.Time) error  { return c.file.SetReadDeadline(t) }
func (c *vsockConn) SetWriteDeadline(t time.Time) error { return c.file.SetWriteDeadline(t) }

func (c *vsockConn) CloseWrite() error {
	raw, err := c.file.SyscallConn()
	if err != nil {
		return err
	}
	var shutdownErr error
	if err := raw.Control(func(fd uintptr) {
		shutdownErr = unix.Shutdown(int(fd), unix.SHUT_WR)
	}); err != nil {
		return err
	}
	return shutdownErr
}

func dialHostVsock(ctx context.Context, port int,
	timeout time.Duration) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_VSOCK,
		unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	addr := &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: uint32(port)}
	err = unix.Connect(fd, addr)
	if err != nil && !errors.Is(err, unix.EINPROGRESS) &&
		!errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
		unix.Close(fd)
		return nil, err
	}
	if err != nil {
		for {
			if ctx.Err() != nil {
				unix.Close(fd)
				return nil, ctx.Err()
			}
			remaining := time.Until(deadline)
			if remaining <= 0 {
				unix.Close(fd)
				return nil, os.ErrDeadlineExceeded
			}
			waitMS := int(min(remaining.Milliseconds(), 100))
			if waitMS < 1 {
				waitMS = 1
			}
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
			n, pollErr := unix.Poll(fds, waitMS)
			if errors.Is(pollErr, unix.EINTR) {
				continue
			}
			if pollErr != nil {
				unix.Close(fd)
				return nil, pollErr
			}
			if n == 0 {
				continue
			}
			soErr, optErr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
			if optErr != nil {
				unix.Close(fd)
				return nil, optErr
			}
			if soErr != 0 {
				unix.Close(fd)
				return nil, unix.Errno(soErr)
			}
			break
		}
	}
	return &vsockConn{file: os.NewFile(uintptr(fd), "vsock"), port: port}, nil
}
