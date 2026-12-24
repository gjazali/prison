// Package vz implements `isolator.Isolator` on macOS using Apple's
// `Virtualization.framework` via the companion `prison-vz` helper binary.
// Each box runs in its own Linux microVM with `virtiofs` directory mounts and
// pure `virtio-vsock` transport (no host bridge or `pf` rules).
package vz

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"prison/internal/isolator"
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

type hostCommand struct {
	name      string
	arguments []string
}

type commandRunner func(ctx context.Context, cmd hostCommand) (stdout, stderr string, status int, err error)

type Driver struct {
	stateDirectory     string
	brokerProxySocket  string
	brokerPort         int
	executable         string
	version            string
	releaseTag         string
	pinnedKernelSHA256 string
	kernelFS           fs.FS
	guestAssets        fs.FS
	progress           func(format string, arguments ...any)

	lookPath      func(file string) (string, error)
	getenv        func(name string) string
	fileExists    func(path string) bool
	run           commandRunner
	httpClient    *http.Client
	commandLineOf func(pid int) string
	uid           int
	tempDir       string

	readinessTimeout  time.Duration
	readinessInterval time.Duration
	stopTimeout       time.Duration
}

func New(options Options) *Driver {
	brokerPort := options.BrokerPort
	if brokerPort <= 0 {
		brokerPort = defaultBrokerPort
	}
	return &Driver{
		stateDirectory:     options.StateDirectory,
		brokerProxySocket:  options.BrokerProxySocket,
		brokerPort:         brokerPort,
		executable:         options.Executable,
		version:            options.Version,
		releaseTag:         options.ReleaseTag,
		pinnedKernelSHA256: options.PinnedKernelSHA256,
		kernelFS:           options.Kernel,
		guestAssets:        options.GuestAssets,
		progress:           options.Progress,

		lookPath:      exec.LookPath,
		getenv:        os.Getenv,
		fileExists:    pathExists,
		run:           runOnHost,
		httpClient:    &http.Client{Timeout: 10 * time.Minute},
		commandLineOf: processCommandLine,
		uid:           os.Getuid(),
		tempDir:       os.TempDir(),

		readinessTimeout:  60 * time.Second,
		readinessInterval: 200 * time.Millisecond,
		stopTimeout:       15 * time.Second,
	}
}

func (driver *Driver) progressf(format string, arguments ...any) {
	if driver.progress != nil {
		driver.progress(format, arguments...)
	}
}

func (driver *Driver) requireStateDirectory() error {
	if driver.stateDirectory == "" {
		return errors.New("the apple-vz isolator has no state directory")
	}
	return nil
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
	_, stderr, status, err := driver.run(ctx, hostCommand{
		name:      helper,
		arguments: []string{"check"},
	})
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
	stdout, stderr, status, err := driver.run(ctx, hostCommand{
		name:      helper,
		arguments: []string{"version"},
	})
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

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func runOnHost(ctx context.Context, cmd hostCommand) (string, string, int, error) {
	process := exec.CommandContext(ctx, cmd.name, cmd.arguments...)
	var stdout, stderr bytes.Buffer
	process.Stdout = &stdout
	process.Stderr = &stderr
	err := process.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return stdout.String(), stderr.String(), exitErr.ExitCode(), nil
		}
		return stdout.String(), stderr.String(), -1, err
	}
	return stdout.String(), stderr.String(), 0, nil
}

var _ isolator.Isolator = (*Driver)(nil)
