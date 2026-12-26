package isolator

import (
	"context"
	"io"
	"io/fs"
)

// TransportKind identifies how the host reaches ports inside a running box.
type TransportKind string

const (
	TransportNone  TransportKind = ""
	TransportTCP   TransportKind = "tcp"
	TransportVsock TransportKind = "vsock"
)

// BoxTransport describes how the host broker reaches a running box. `Address`
// is the box IPv4 address for `TransportTCP` or the host Unix socket path for
// `TransportVsock`.
type BoxTransport struct {
	Kind    TransportKind
	Address string
}

func (t BoxTransport) Ready() bool {
	return t.Kind != TransportNone && t.Address != ""
}

// BoxInfo describes one box. `Transport` is empty when the box is not running
// or the transport is unknown.
type BoxInfo struct {
	Name      string
	Exists    bool
	Running   bool
	Network   string
	Transport BoxTransport
	Image     string
}

// NetworkInfo describes a box network. `Gateway` is the host address that
// guests use. `RequiresHostFirewall` is true when guests use a host IP
// interface that requires packet filter rules.
type NetworkInfo struct {
	Name                 string
	Exists               bool
	HostOnly             bool
	RequiresHostFirewall bool
	Gateway              string
	SubnetV4             string
}

type Mount struct {
	Source   string
	Target   string
	ReadOnly bool
}

type DiskMount struct {
	Source   string
	Target   string
	ReadOnly bool
}

type PortMapping struct {
	Host  int
	Guest int
}

type CreateSpec struct {
	Name        string
	Image       string
	Network     string
	CPUs        int
	Memory      string
	Mounts      []Mount
	Disks       []DiskMount
	Tmpfs       []string
	Environment []string
	Command     []string
}

// ExecSpec uses the matching stream of the prison process for a nil stream.
type ExecSpec struct {
	Box         string
	Command     []string
	TTY         bool
	Interactive bool
	WorkDir     string
	UID         int
	GID         int
	Environment []string
	Stdin       io.Reader
	Stdout      io.Writer
	Stderr      io.Writer
	Resizes     <-chan struct{}
}

// BuildSpec describes one image build. Set either `ContextFS` or `Context`.
// `Dockerfile` is relative to that context, and an empty value selects the
// default of the isolator.
type BuildSpec struct {
	Tag        string
	Context    string
	ContextFS  fs.FS
	Dockerfile string
	Args       map[string]string
	NoCache    bool
	Output     io.Writer
}

// DoctorEntry is one labeled diagnostic item reported by an isolator.
type DoctorEntry struct {
	Label string
	Value string
}

// DoctorSection groups related diagnostic entries under an optional heading.
type DoctorSection struct {
	Title   string
	Entries []DoctorEntry
}

// BoxRuntime manages the lifecycle and command execution of microVM boxes.
// `Create` and `Start` return only when the box accepts `Exec`. `Exec` returns
// an error only when the command cannot run.
type BoxRuntime interface {
	Box(ctx context.Context, name string) (BoxInfo, error)
	ListBoxes(ctx context.Context) ([]BoxInfo, error)
	Create(ctx context.Context, spec CreateSpec) error
	Start(ctx context.Context, name string) error
	Stop(ctx context.Context, name string) error
	Delete(ctx context.Context, name string) error
	Logs(ctx context.Context, name string, w io.Writer) error
	Exec(ctx context.Context, spec ExecSpec) (int, error)
}

type ImageStore interface {
	ImageExists(ctx context.Context, tag string) (bool, error)
	ListImages(ctx context.Context) ([]string, error)
	DeleteImage(ctx context.Context, tag string) error
}

type ImageBuilder interface {
	Build(ctx context.Context, spec BuildSpec) error
	ComposeImage(ctx context.Context, tag, baseTag string, inmateTags []string) error
}

// BuilderLifecycle is an optional interface for image builders that manage a
// dedicated builder process or microVM between builds.
type BuilderLifecycle interface {
	ReleaseBuilder(ctx context.Context) error
	DeleteBuilder(ctx context.Context) (bool, error)
}

type NetworkManager interface {
	Network(ctx context.Context, name string) (NetworkInfo, error)
	EnsureNetwork(ctx context.Context, name string) error
}

// Isolator composes the box, image, network, and diagnostic capabilities that
// `internal/session` requires.
type Isolator interface {
	Require(ctx context.Context) error
	Doctor(ctx context.Context) []DoctorSection
	BoxRuntime
	ImageStore
	ImageBuilder
	NetworkManager
}

// ReleaseBuilder frees resources kept by a managed image builder when
// `builder` implements `BuilderLifecycle`.
func ReleaseBuilder(ctx context.Context, builder ImageBuilder) error {
	if lifecycle, ok := builder.(BuilderLifecycle); ok {
		return lifecycle.ReleaseBuilder(ctx)
	}
	return nil
}

// DeleteBuilder removes a managed image builder and its cache when `builder`
// implements `BuilderLifecycle`.
func DeleteBuilder(ctx context.Context, builder ImageBuilder) (bool, error) {
	if lifecycle, ok := builder.(BuilderLifecycle); ok {
		return lifecycle.DeleteBuilder(ctx)
	}
	return false, nil
}
