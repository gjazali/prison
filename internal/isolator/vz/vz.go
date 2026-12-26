// Package vz implements `isolator.Isolator` on macOS using Apple's
// `Virtualization.framework` via the companion `prison-vz` helper binary.
// Each box runs in its own Linux microVM with `virtiofs` directory mounts and
// pure `virtio-vsock` transport (no host bridge or `pf` rules).
package vz

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"prison/internal/isolator"
	"prison/internal/isolator/vmdriver"
)

const (
	helperBinaryName      = "prison-vz"
	helperEnvVariable     = "PRISON_VZ_HELPER"
	expectedHelperVersion = "prison-vz 1"
	// defaultBrokerPort matches `protocol.DefaultBrokerPort` to avoid
	// importing `internal/broker/protocol`.
	defaultBrokerPort = 8787
)

// Compile-time release metadata (injected via `-ldflags` in `release.yml`).
var (
	ReleaseTag         = ""
	PinnedKernelSHA256 = ""
)

type Options struct {
	StateDirectory     string
	BrokerProxySocket  string
	BrokerPort         int
	Executable         string
	Version            string
	ReleaseTag         string
	PinnedKernelSHA256 string
	Kernel             fs.FS
	GuestAssets        fs.FS
	Progress           func(format string, arguments ...any)
}

type Driver struct {
	vm                 *vmdriver.Core[boxRecord]
	brokerProxySocket  string
	brokerPort         int
	executable         string
	version            string
	releaseTag         string
	pinnedKernelSHA256 string
	kernelFS           fs.FS
	guestAssets        fs.FS

	lookPath      func(file string) (string, error)
	getenv        func(name string) string
	fileExists    func(path string) bool
	run           vmdriver.CommandRunner
	httpClient    *http.Client
	commandLineOf func(pid int) string
	uid           int
	tempDir       string
}

func New(options Options) *Driver {
	brokerPort := options.BrokerPort
	if brokerPort <= 0 {
		brokerPort = defaultBrokerPort
	}
	driver := &Driver{
		brokerProxySocket:  options.BrokerProxySocket,
		brokerPort:         brokerPort,
		executable:         options.Executable,
		version:            options.Version,
		releaseTag:         options.ReleaseTag,
		pinnedKernelSHA256: options.PinnedKernelSHA256,
		kernelFS:           options.Kernel,
		guestAssets:        options.GuestAssets,

		lookPath:      exec.LookPath,
		getenv:        os.Getenv,
		fileExists:    vmdriver.PathExists,
		run:           vmdriver.RunCommand,
		httpClient:    &http.Client{Timeout: 10 * time.Minute},
		commandLineOf: processCommandLine,
		uid:           os.Getuid(),
		tempDir:       os.TempDir(),
	}
	driver.vm = vmdriver.New(vmdriver.Options[boxRecord]{
		DriverName:        "apple-vz",
		StateDirectory:    options.StateDirectory,
		LockDirMode:       0o700,
		Progress:          options.Progress,
		ReadinessTimeout:  60 * time.Second,
		ReadinessInterval: 200 * time.Millisecond,
		StopTimeout:       15 * time.Second,
		Hooks: vmdriver.Hooks[boxRecord]{
			IsRunning:        func(name string) bool { return driver.processOf(name) != 0 },
			Transport:        driver.boxTransport,
			VsockPath:        driver.boxSocketPath,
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

func (driver *Driver) helperPath() (string, error) {
	if override := strings.TrimSpace(driver.getenv(helperEnvVariable)); override != "" {
		if driver.fileExists(override) {
			return filepath.Abs(override)
		}
		return "", fmt.Errorf("%s=%q does not exist", helperEnvVariable, override)
	}
	if driver.executable != "" {
		sibling := filepath.Join(filepath.Dir(driver.executable), helperBinaryName)
		if driver.fileExists(sibling) {
			return filepath.Abs(sibling)
		}
	}
	path, err := driver.lookPath(helperBinaryName)
	if err != nil {
		return "", fmt.Errorf("`%s` not found next to `prison` or on PATH. Run `make build`",
			helperBinaryName)
	}
	return filepath.Abs(path)
}

func (driver *Driver) Require(ctx context.Context) error {
	helper, err := driver.helperPath()
	if err != nil {
		return err
	}
	if err := driver.checkHelperVersion(ctx, helper); err != nil {
		return err
	}
	_, stderr, status, err := vmdriver.CaptureCommand(ctx, driver.run, helper, "check")
	if err != nil {
		return fmt.Errorf("cannot run `%s check`: %w", helper, err)
	}
	if status != 0 {
		detail := strings.TrimSpace(stderr)
		if detail == "" {
			detail = fmt.Sprintf("exit status %d", status)
		}
		return fmt.Errorf("macOS Virtualization.framework is not ready: %s", detail)
	}
	return nil
}

func (driver *Driver) checkHelperVersion(ctx context.Context, helper string) error {
	stdout, stderr, status, err := vmdriver.CaptureCommand(ctx, driver.run, helper, "version")
	if err != nil {
		return fmt.Errorf("cannot run `%s version`: %w", helper, err)
	}
	if status != 0 {
		detail := strings.TrimSpace(stderr)
		if detail == "" {
			detail = fmt.Sprintf("exit status %d", status)
		}
		return fmt.Errorf("`%s version` failed: %s. Run `make build`",
			helper, detail)
	}
	got := strings.TrimSpace(stdout)
	if got != expectedHelperVersion {
		return fmt.Errorf("`%s` version is %q, want %q. Run `make build`",
			helper, got, expectedHelperVersion)
	}
	return nil
}

var (
	_ isolator.Isolator         = (*Driver)(nil)
	_ isolator.BuilderLifecycle = (*Driver)(nil)
)
