// Package vmdriver provides shared lifecycle, directory layout, image store,
// build, kernel unpacking, and process helpers for microVM isolators.
package vmdriver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"prison/internal/flock"
	"prison/internal/isolator"
	"prison/internal/isolator/vmstore"
	"prison/internal/machine"
	"prison/internal/ocilayout"
)

const (
	BoxRecordFile       = "box.json"
	BoxDiskFile         = "rootfs.ext4"
	ConfigDiskFile      = "config.disk"
	ConsoleLogFile      = "console.log"
	DefaultDockerfile   = "Dockerfile"
	DefaultCPUs         = 2
	DefaultMemoryMiB    = 2048
	LogTailLines        = 20
	boxLockPollInterval = 15 * time.Millisecond
)

var NetworkNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

type Record interface {
	Base() BoxRecord
}

type BoxRecord struct {
	Name      string            `json:"name"`
	Image     string            `json:"image"`
	Network   string            `json:"network"`
	CPUs      int               `json:"cpus"`
	MemoryMiB int               `json:"memory_mib"`
	Mounts    []machine.Mount   `json:"mounts,omitempty"`
	Disks     []vmstore.BoxDisk `json:"disks,omitempty"`
}

func (record BoxRecord) Base() BoxRecord {
	return record
}

// Hooks supplies hypervisor-specific operations to `Core`. `Transport`,
// `ValidateCreate`, and `ConfigureMachine` are optional.
type Hooks[R Record] struct {
	IsRunning        func(name string) bool
	Transport        func(record R) isolator.BoxTransport
	VsockPath        func(name string) (string, error)
	ValidateCreate   func(spec isolator.CreateSpec) error
	EnsureDisk       func(ctx context.Context, tag string, output io.Writer) (string, error)
	PrepareRecord    func(base BoxRecord) (R, error)
	ConfigureMachine func(record R, cfg *machine.Config) error
	CopyDisk         func(ctx context.Context, record R, source, destination string) error
	Boot             func(ctx context.Context, record R) error
	Stop             func(ctx context.Context, name string) error
}

type Options[R Record] struct {
	DriverName        string
	StateDirectory    string
	LockDirMode       os.FileMode
	Progress          func(format string, arguments ...any)
	ReadinessTimeout  time.Duration
	ReadinessInterval time.Duration
	StopTimeout       time.Duration
	Hooks             Hooks[R]
}

type Core[R Record] struct {
	driverName        string
	stateDirectory    string
	lockDirMode       os.FileMode
	progress          func(format string, arguments ...any)
	readinessTimeout  time.Duration
	readinessInterval time.Duration
	stopTimeout       time.Duration
	hooks             Hooks[R]
}

func New[R Record](options Options[R]) *Core[R] {
	lockDirMode := options.LockDirMode
	if lockDirMode == 0 {
		lockDirMode = 0o700
	}
	readinessTimeout := options.ReadinessTimeout
	if readinessTimeout <= 0 {
		readinessTimeout = 60 * time.Second
	}
	readinessInterval := options.ReadinessInterval
	if readinessInterval <= 0 {
		readinessInterval = 250 * time.Millisecond
	}
	stopTimeout := options.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = 20 * time.Second
	}
	return &Core[R]{
		driverName:        options.DriverName,
		stateDirectory:    options.StateDirectory,
		lockDirMode:       lockDirMode,
		progress:          options.Progress,
		readinessTimeout:  readinessTimeout,
		readinessInterval: readinessInterval,
		stopTimeout:       stopTimeout,
		hooks:             options.Hooks,
	}
}

func PathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (core *Core[R]) StateDirectory() string {
	return core.stateDirectory
}

func (core *Core[R]) RequireStateDirectory() error {
	if core.stateDirectory == "" {
		return fmt.Errorf("the %s isolator has no state directory", core.driverName)
	}
	return nil
}

func (core *Core[R]) Progressf(format string, arguments ...any) {
	if core.progress != nil {
		core.progress(format, arguments...)
	}
}

func (core *Core[R]) BoxesDirectory() string {
	return filepath.Join(core.stateDirectory, "boxes")
}

func (core *Core[R]) BoxDirectory(name string) string {
	return filepath.Join(core.BoxesDirectory(), name)
}

func (core *Core[R]) ImagesDirectory() string {
	return filepath.Join(core.stateDirectory, "images")
}

func (core *Core[R]) ImageStore() ocilayout.Store {
	return ocilayout.Store{Root: core.ImagesDirectory()}
}

func (core *Core[R]) ImageDirectory(tag string) string {
	return core.ImageStore().ImageDir(tag)
}

func (core *Core[R]) LayoutPath(tag string) string {
	return core.ImageStore().LayoutPath(tag)
}

func (core *Core[R]) DiskPath(tag string) string {
	return core.ImageStore().DiskPath(tag, BoxDiskFile)
}

func (core *Core[R]) lockBoxes() (func(), error) {
	return flock.LockDir(core.BoxesDirectory(), core.lockDirMode)
}

func (core *Core[R]) lockBox(
	ctx context.Context, name string,
) (func(), error) {
	if err := os.MkdirAll(core.BoxesDirectory(), core.lockDirMode); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", core.BoxesDirectory(), err)
	}
	lockDir := filepath.Join(core.BoxesDirectory(), ".locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", lockDir, err)
	}
	sum := sha256.Sum256([]byte(name))
	lockPath := filepath.Join(lockDir, hex.EncodeToString(sum[:])+".lock")
	return flock.LockExclusiveContext(ctx, lockPath, boxLockPollInterval)
}

func (core *Core[R]) ReadRecord(name string) (R, bool, error) {
	return vmstore.ReadRecord[R](core.BoxDirectory(name), BoxRecordFile, name)
}

func (core *Core[R]) ListRecords() ([]R, error) {
	return vmstore.ListRecords[R](core.BoxesDirectory(), BoxRecordFile)
}

func (core *Core[R]) LogPath(name string) string {
	return filepath.Join(core.BoxDirectory(name), ConsoleLogFile)
}

func (core *Core[R]) StopTimeout() time.Duration {
	return core.stopTimeout
}

func (core *Core[R]) WaitForAgent(
	ctx context.Context,
	label, vsockPath, logPath string,
	exited <-chan struct{},
) error {
	return WaitForAgent(
		ctx, label, vsockPath, logPath, exited,
		core.readinessTimeout, core.readinessInterval,
	)
}
