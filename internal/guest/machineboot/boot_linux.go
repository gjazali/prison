//go:build linux

package machineboot

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"prison/internal/guest/procrun"
	"prison/internal/machine"
)

const MachineFlag = "--machine"

type kernelMount struct {
	source, target, filesystem, options string
	flags                               uintptr
}

const (
	noDevices    = unix.MS_NOSUID | unix.MS_NODEV
	noExecutable = noDevices | unix.MS_NOEXEC
)

// machineMounts are the mounts that a container runtime makes. In a microVM,
// `prison-guest` makes them as PID 1.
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

func Boot(runner *procrun.Runner,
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

// raiseOpenFileLimit raises PID 1 above the initial Linux file limit so
// toolchains inside microVMs do not run out of file descriptors.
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

func prepareMachine(runner *procrun.Runner,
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
	if _, err := runner.Run("ip", "link", "set", "lo", "up"); err != nil {
		return none, fmt.Errorf("cannot bring up the loopback: %w", err)
	}
	if len(config.Command) == 0 {
		return none, errors.New("the configuration disk has no command")
	}
	return config, nil
}

// mountShares mounts the shares in order so that a nested target is inside
// its parent.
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
