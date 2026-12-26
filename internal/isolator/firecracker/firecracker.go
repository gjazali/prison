// Package firecracker implements `isolator.Isolator` with AWS Firecracker on
// Linux. Each box runs in its own microVM.
package firecracker

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/isolator"
	"prison/internal/isolator/vmdriver"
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
	vm              *vmdriver.Core[boxRecord]
	kernel          fs.FS
	nfsAsk          func(ctx context.Context, socketPath string, request nfsexport.Request) error
	lookPath        func(file string) (string, error)
	deviceIsUsable  func(path string) bool
	runVersionCheck func(ctx context.Context, path string) (string, error)
	run             vmdriver.CommandRunner
	getenv          func(name string) string
	fileExists      func(path string) bool
	sysfsNet        string
	uid             int
	gid             int
	procfs          string
	helperSource    func() (string, error)
}

func New(options Options) *Driver {
	nfsAsk := options.NFSAsk
	if nfsAsk == nil {
		nfsAsk = nfsexport.Ask
	}
	driver := &Driver{
		kernel:          options.Kernel,
		nfsAsk:          nfsAsk,
		lookPath:        exec.LookPath,
		deviceIsUsable:  readableAndWritable,
		runVersionCheck: firstLineOfVersion,
		run:             vmdriver.RunCommand,
		getenv:          os.Getenv,
		fileExists:      vmdriver.PathExists,
		sysfsNet:        "/sys/class/net",
		uid:             os.Getuid(),
		gid:             os.Getgid(),
		procfs:          "/proc",
		helperSource:    os.Executable,
	}
	driver.vm = vmdriver.New(vmdriver.Options[boxRecord]{
		DriverName:        "aws-firecracker",
		StateDirectory:    options.StateDirectory,
		LockDirMode:       0o755,
		Progress:          options.Progress,
		ReadinessTimeout:  60 * time.Second,
		ReadinessInterval: 250 * time.Millisecond,
		StopTimeout:       20 * time.Second,
		Hooks: vmdriver.Hooks[boxRecord]{
			IsRunning:        func(name string) bool { return driver.processOf(name) != 0 },
			Transport:        driver.boxTransport,
			VsockPath:        driver.vsockPath,
			ValidateCreate:   driver.validateCreate,
			EnsureDisk:       driver.ensureDisk,
			PrepareRecord:    driver.prepareRecord,
			ConfigureMachine: driver.configureMachine,
			CopyDisk:         driver.copyDisk,
			Boot:             driver.boot,
			Stop:             driver.stopBox,
		},
	})
	return driver
}

func (driver *Driver) Box(ctx context.Context, name string) (isolator.BoxInfo, error) {
	return driver.vm.Box(ctx, name)
}

func (driver *Driver) ListBoxes(ctx context.Context) ([]isolator.BoxInfo, error) {
	return driver.vm.ListBoxes(ctx)
}

func (driver *Driver) Create(ctx context.Context, spec isolator.CreateSpec) error {
	return driver.vm.Create(ctx, spec)
}

func (driver *Driver) Start(ctx context.Context, name string) error {
	return driver.vm.Start(ctx, name)
}

func (driver *Driver) Stop(ctx context.Context, name string) error {
	return driver.vm.Stop(ctx, name)
}

func (driver *Driver) Delete(ctx context.Context, name string) error {
	return driver.vm.Delete(ctx, name)
}

func (driver *Driver) Logs(ctx context.Context, name string, w io.Writer) error {
	return driver.vm.Logs(ctx, name, w)
}

func (driver *Driver) Exec(ctx context.Context, spec isolator.ExecSpec) (int, error) {
	return driver.vm.Exec(ctx, spec)
}

func (driver *Driver) ImageExists(ctx context.Context, tag string) (bool, error) {
	return driver.vm.ImageExists(ctx, tag)
}

func (driver *Driver) ListImages(ctx context.Context) ([]string, error) {
	return driver.vm.ListImages(ctx)
}

func (driver *Driver) DeleteImage(ctx context.Context, tag string) error {
	return driver.vm.DeleteImage(ctx, tag)
}

func (driver *Driver) ComposeImage(
	ctx context.Context, tag, baseTag string, inmateTags []string,
) error {
	return driver.vm.ComposeImage(ctx, tag, baseTag, inmateTags)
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
