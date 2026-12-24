package isolator

import (
	"context"
	"io"
	"io/fs"
)

// BoxInfo describes one box. `Address`, `VsockSocket`, and `Network` are empty
// when the box is not running or the value is unknown.
type BoxInfo struct {
	Name        string
	Exists      bool
	Running     bool
	Network     string
	Address     string
	VsockSocket string
	Image       string
}

// NetworkInfo describes a box network. `Gateway` is the host address that
// guests use.
type NetworkInfo struct {
	Name     string
	Exists   bool
	HostOnly bool
	Gateway  string
	SubnetV4 string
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

// Isolator creates and manages microVM boxes, images, and logical networks.
// `Create` and `Start` return only when the box accepts `Exec`. `Exec` returns
// an error only when the command cannot run. `ReleaseBuilder` frees the
// resources that the isolator keeps between builds.
type Isolator interface {
	Require(ctx context.Context) error

	Box(ctx context.Context, name string) (BoxInfo, error)
	ListBoxes(ctx context.Context) ([]BoxInfo, error)
	Create(ctx context.Context, spec CreateSpec) error
	Start(ctx context.Context, name string) error
	Stop(ctx context.Context, name string) error
	Delete(ctx context.Context, name string) error
	Logs(ctx context.Context, name string, w io.Writer) error
	Exec(ctx context.Context, spec ExecSpec) (int, error)

	ImageExists(ctx context.Context, tag string) (bool, error)
	ListImages(ctx context.Context) ([]string, error)
	DeleteImage(ctx context.Context, tag string) error
	Build(ctx context.Context, spec BuildSpec) error
	ComposeImage(ctx context.Context, tag, baseTag string, inmateTags []string) error
	ReleaseBuilder(ctx context.Context) error
	DeleteBuilder(ctx context.Context) (bool, error)

	Network(ctx context.Context, name string) (NetworkInfo, error)
	EnsureNetwork(ctx context.Context, name string) error

	Doctor(ctx context.Context) []DoctorSection
}
