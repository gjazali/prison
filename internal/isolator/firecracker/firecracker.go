// Package firecracker implements `isolator.Isolator` with AWS Firecracker on
// Linux. Each box runs in its own microVM.
package firecracker

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/isolator"
	"prison/internal/nfsexport"
)

const (
	firecrackerBinary = "firecracker"
	kvmDevicePath     = "/dev/kvm"
)

type Options struct {
	StateDirectory string
	Kernel         fs.FS
	Progress       func(format string, arguments ...any)
	NFSAsk         func(ctx context.Context, socketPath string, request nfsexport.Request) error
}

type Driver struct {
	stateDirectory  string
	kernel          fs.FS
	progress        func(format string, arguments ...any)
	nfsAsk          func(ctx context.Context, socketPath string, request nfsexport.Request) error
	lookPath        func(file string) (string, error)
	deviceIsUsable  func(path string) bool
	runVersionCheck func(ctx context.Context, path string) (string, error)
	run             commandRunner
	getenv          func(name string) string
	fileExists      func(path string) bool
	sysfsNet        string
	uid             int
	gid             int
	procfs          string
	helperSource    func() (string, error)

	readinessTimeout  time.Duration
	readinessInterval time.Duration
	stopTimeout       time.Duration
}

func New(options Options) *Driver {
	nfsAsk := options.NFSAsk
	if nfsAsk == nil {
		nfsAsk = nfsexport.Ask
	}
	return &Driver{
		stateDirectory:  options.StateDirectory,
		kernel:          options.Kernel,
		progress:        options.Progress,
		nfsAsk:          nfsAsk,
		lookPath:        exec.LookPath,
		deviceIsUsable:  readableAndWritable,
		runVersionCheck: firstLineOfVersion,
		run:             runOnHost,
		getenv:          os.Getenv,
		fileExists:      pathExists,
		sysfsNet:        "/sys/class/net",
		uid:             os.Getuid(),
		gid:             os.Getgid(),
		procfs:          "/proc",
		helperSource:    os.Executable,

		readinessTimeout:  60 * time.Second,
		readinessInterval: 250 * time.Millisecond,
		stopTimeout:       20 * time.Second,
	}
}

func (driver *Driver) progressf(format string, arguments ...any) {
	if driver.progress != nil {
		driver.progress(format, arguments...)
	}
}

func (driver *Driver) Require(ctx context.Context) error {
	if _, err := driver.lookPath(firecrackerBinary); err != nil {
		return fmt.Errorf("`firecracker` not found. Install it from " +
			"https://github.com/firecracker-microvm/firecracker/releases")
	}
	if !driver.deviceIsUsable(kvmDevicePath) {
		return fmt.Errorf("cannot use %s. Add the user to the `kvm` group",
			kvmDevicePath)
	}
	return nil
}

func (driver *Driver) Doctor(ctx context.Context) []isolator.DoctorSection {
	var entries []isolator.DoctorEntry
	path, err := driver.lookPath(firecrackerBinary)
	if err != nil {
		entries = append(entries, isolator.DoctorEntry{
			Label: "firecracker",
			Value: "not found on PATH",
		})
	} else {
		version, err := driver.runVersionCheck(ctx, path)
		if err != nil {
			version = fmt.Sprintf("cannot read the version: %v", err)
		}
		entries = append(entries, isolator.DoctorEntry{
			Label: "firecracker",
			Value: fmt.Sprintf("%s (%s)", path, version),
		})
	}
	kvmState := "usable"
	if !driver.deviceIsUsable(kvmDevicePath) {
		kvmState = "not usable"
	}
	entries = append(entries, isolator.DoctorEntry{
		Label: "kvm",
		Value: fmt.Sprintf("%s %s", kvmDevicePath, kvmState),
	})
	builder, err := driver.builderAddress()
	if err != nil {
		builder = err.Error()
	}
	entries = append(entries, isolator.DoctorEntry{
		Label: "buildkit",
		Value: builder,
	})
	kernel, err := driver.readKernelFile(kernelVersionFile)
	kernelState := strings.TrimSpace(string(kernel))
	if err != nil {
		kernelState = "missing. Run `make kernel`"
	}
	entries = append(entries, isolator.DoctorEntry{
		Label: "kernel",
		Value: kernelState,
	})
	for _, tool := range []struct{ name, label, fix string }{
		{"exportfs", "nfs server", "Install `nfs-kernel-server`"},
		{"nft", "nftables", "Install `nftables`"},
	} {
		state := "installed"
		if _, err := driver.lookPath(tool.name); err != nil &&
			!driver.fileExists("/usr/sbin/"+tool.name) {
			state = "missing. " + tool.fix
		}
		entries = append(entries, isolator.DoctorEntry{
			Label: tool.label,
			Value: state,
		})
	}
	helperState := "current"
	if !driver.nfsHelperIsCurrent(ctx) {
		helperState = "missing or outdated. Run `prison up`"
	}
	entries = append(entries, isolator.DoctorEntry{
		Label: "nfs helper",
		Value: helperState,
	})
	return []isolator.DoctorSection{{Entries: entries}}
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readableAndWritable(path string) bool {
	return unix.Access(path, unix.R_OK|unix.W_OK) == nil
}

func firstLineOfVersion(ctx context.Context, path string) (string, error) {
	output, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return "", err
	}
	for index, character := range output {
		if character == '\n' {
			return string(output[:index]), nil
		}
	}
	return string(output), nil
}

var _ isolator.Isolator = (*Driver)(nil)
