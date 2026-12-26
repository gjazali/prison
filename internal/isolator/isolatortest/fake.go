// Package isolatortest provides a configurable in-memory test double for
// `isolator.Isolator` and `isolator.BuilderLifecycle`.
package isolatortest

import (
	"context"
	"io"
	"io/fs"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"

	"prison/internal/isolator"
)

type ComposeRecord struct {
	Tag        string
	BaseTag    string
	InmateTags []string
}

// Fake is an in-memory implementation of `isolator.Isolator` and
// `isolator.BuilderLifecycle` for unit tests.
type Fake struct {
	mu sync.Mutex

	Boxes          map[string]isolator.BoxInfo
	Images         map[string]bool
	Networks       map[string]isolator.NetworkInfo
	DoctorSections []isolator.DoctorSection
	BuilderPresent bool

	Fail map[string]error

	OnExec func(ctx context.Context, spec isolator.ExecSpec) (int, error)

	Calls          []string
	CreatedSpecs   []isolator.CreateSpec
	ExecSpecs      []isolator.ExecSpec
	BuildSpecs     []isolator.BuildSpec
	BuiltFiles     map[string]string
	Composed       []ComposeRecord
	StartedBoxes   []string
	StoppedBoxes   []string
	DeletedBoxes   []string
	DeletedImages  []string
	ReleasedCount  int
	DeletedBuilder int
}

func New() *Fake {
	return &Fake{
		Boxes:      map[string]isolator.BoxInfo{},
		Images:     map[string]bool{},
		Networks:   map[string]isolator.NetworkInfo{},
		Fail:       map[string]error{},
		BuiltFiles: map[string]string{},
	}
}

func (f *Fake) recordLocked(method string, arguments ...string) error {
	f.Calls = append(f.Calls, strings.Join(append([]string{method}, arguments...), " "))
	return f.Fail[method]
}

func (f *Fake) AddImages(tags ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Images == nil {
		f.Images = map[string]bool{}
	}
	for _, tag := range tags {
		f.Images[tag] = true
	}
}

func (f *Fake) HasImage(tag string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Images[tag]
}

func (f *Fake) ImageList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.imageListLocked()
}

func (f *Fake) imageListLocked() []string {
	tags := make([]string, 0, len(f.Images))
	for tag, present := range f.Images {
		if present {
			tags = append(tags, tag)
		}
	}
	sort.Strings(tags)
	return tags
}

func (f *Fake) CallLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Calls)
}

func (f *Fake) BuildTags() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var built []string
	for _, line := range f.Calls {
		if tag, ok := strings.CutPrefix(line, "Build "); ok {
			built = append(built, tag)
		}
	}
	return built
}

func (f *Fake) BuildSpecByTag(tag string) (isolator.BuildSpec, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, spec := range f.BuildSpecs {
		if spec.Tag == tag {
			return spec, true
		}
	}
	return isolator.BuildSpec{}, false
}

func (f *Fake) BuiltFile(key string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	value, ok := f.BuiltFiles[key]
	return value, ok
}

func (f *Fake) Require(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recordLocked("Require")
}

func (f *Fake) Doctor(ctx context.Context) []isolator.DoctorSection {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = f.recordLocked("Doctor")
	return slices.Clone(f.DoctorSections)
}

func (f *Fake) Box(ctx context.Context, name string) (isolator.BoxInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("Box", name); err != nil {
		return isolator.BoxInfo{}, err
	}
	if box, ok := f.Boxes[name]; ok {
		return box, nil
	}
	return isolator.BoxInfo{Name: name}, nil
}

func (f *Fake) ListBoxes(ctx context.Context) ([]isolator.BoxInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("ListBoxes"); err != nil {
		return nil, err
	}
	boxes := make([]isolator.BoxInfo, 0, len(f.Boxes))
	for _, box := range f.Boxes {
		boxes = append(boxes, box)
	}
	sort.Slice(boxes, func(first, second int) bool {
		return boxes[first].Name < boxes[second].Name
	})
	return boxes, nil
}

func (f *Fake) Create(ctx context.Context, spec isolator.CreateSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("Create", spec.Name); err != nil {
		return err
	}
	f.CreatedSpecs = append(f.CreatedSpecs, spec)
	if f.Boxes == nil {
		f.Boxes = map[string]isolator.BoxInfo{}
	}
	f.Boxes[spec.Name] = isolator.BoxInfo{
		Name:    spec.Name,
		Exists:  true,
		Running: true,
		Network: spec.Network,
		Image:   spec.Image,
	}
	return nil
}

func (f *Fake) Start(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("Start", name); err != nil {
		return err
	}
	f.StartedBoxes = append(f.StartedBoxes, name)
	if box, ok := f.Boxes[name]; ok {
		box.Running = true
		f.Boxes[name] = box
	}
	return nil
}

func (f *Fake) Stop(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("Stop", name); err != nil {
		return err
	}
	f.StoppedBoxes = append(f.StoppedBoxes, name)
	if box, ok := f.Boxes[name]; ok {
		box.Running = false
		f.Boxes[name] = box
	}
	return nil
}

func (f *Fake) Delete(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("Delete", name); err != nil {
		return err
	}
	f.DeletedBoxes = append(f.DeletedBoxes, name)
	delete(f.Boxes, name)
	return nil
}

func (f *Fake) Logs(ctx context.Context, name string, w io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recordLocked("Logs", name)
}

func (f *Fake) Exec(ctx context.Context, spec isolator.ExecSpec) (int, error) {
	f.mu.Lock()
	err := f.recordLocked("Exec", spec.Box)
	if err != nil {
		f.mu.Unlock()
		return 0, err
	}
	f.ExecSpecs = append(f.ExecSpecs, spec)
	onExec := f.OnExec
	f.mu.Unlock()
	if onExec != nil {
		return onExec(ctx, spec)
	}
	return 0, nil
}

func (f *Fake) ImageExists(ctx context.Context, tag string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Images[tag], f.recordLocked("ImageExists", tag)
}

func (f *Fake) ListImages(ctx context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("ListImages"); err != nil {
		return nil, err
	}
	return f.imageListLocked(), nil
}

func (f *Fake) DeleteImage(ctx context.Context, tag string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("DeleteImage", tag); err != nil {
		return err
	}
	f.DeletedImages = append(f.DeletedImages, tag)
	delete(f.Images, tag)
	return nil
}

func (f *Fake) Build(ctx context.Context, spec isolator.BuildSpec) error {
	localFiles := map[string]string{}
	sourceFS := spec.ContextFS
	if sourceFS == nil && spec.Context != "" {
		sourceFS = os.DirFS(spec.Context)
	}
	if sourceFS != nil {
		walkErr := fs.WalkDir(sourceFS, ".", func(
			name string, entry fs.DirEntry, err error,
		) error {
			if err != nil || entry.IsDir() {
				return err
			}
			contents, err := fs.ReadFile(sourceFS, name)
			if err != nil {
				return err
			}
			localFiles[spec.Tag+"/"+name] = string(contents)
			return nil
		})
		if walkErr != nil {
			return walkErr
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("Build", spec.Tag); err != nil {
		return err
	}
	if f.BuiltFiles == nil {
		f.BuiltFiles = map[string]string{}
	}
	for key, value := range localFiles {
		f.BuiltFiles[key] = value
	}
	f.BuildSpecs = append(f.BuildSpecs, spec)
	if f.Images == nil {
		f.Images = map[string]bool{}
	}
	f.Images[spec.Tag] = true
	return nil
}

func (f *Fake) ComposeImage(
	ctx context.Context, tag, baseTag string, inmateTags []string,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("ComposeImage", tag); err != nil {
		return err
	}
	f.Composed = append(f.Composed, ComposeRecord{
		Tag:        tag,
		BaseTag:    baseTag,
		InmateTags: slices.Clone(inmateTags),
	})
	if f.Images == nil {
		f.Images = map[string]bool{}
	}
	f.Images[tag] = true
	return nil
}

func (f *Fake) ReleaseBuilder(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ReleasedCount++
	return f.recordLocked("ReleaseBuilder")
}

func (f *Fake) DeleteBuilder(ctx context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("DeleteBuilder"); err != nil {
		return false, err
	}
	if !f.BuilderPresent {
		return false, nil
	}
	f.BuilderPresent = false
	f.DeletedBuilder++
	return true, nil
}

func (f *Fake) Network(
	ctx context.Context, name string,
) (isolator.NetworkInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recordLocked("Network", name); err != nil {
		return isolator.NetworkInfo{}, err
	}
	if info, ok := f.Networks[name]; ok {
		return info, nil
	}
	return isolator.NetworkInfo{
		Name:     name,
		Exists:   true,
		HostOnly: true,
	}, nil
}

func (f *Fake) EnsureNetwork(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recordLocked("EnsureNetwork", name)
}

var (
	_ isolator.Isolator         = (*Fake)(nil)
	_ isolator.BuilderLifecycle = (*Fake)(nil)
)
