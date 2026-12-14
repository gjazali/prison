package image

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"prison/internal/isolator"
	"prison/internal/plugin"
)

const contextDirectoryMode = 0o755

// contextFileMode applies to every file because embedded filesystems carry
// no modes. Dockerfiles set other modes with `COPY --chmod`.
const contextFileMode = 0o644

// maxParallelInmateBuilds caps concurrent BuildKit builds when multiple
// independent inmate layers are missing on the same base image.
const maxParallelInmateBuilds = 3

type imageBuilder interface {
	ImageExists(ctx context.Context, tag string) (bool, error)
	DeleteImage(ctx context.Context, tag string) error
	Build(ctx context.Context, spec isolator.BuildSpec) error
	ComposeImage(ctx context.Context, tag, baseTag string, inmateTags []string) error
	ReleaseBuilder(ctx context.Context) error
}

func Ensure(
	ctx context.Context, c imageBuilder, plan *Plan, out io.Writer,
) error {
	if out == nil {
		out = io.Discard
	}
	started, err := EnsureKeepingBuilder(ctx, c, plan, out)
	if started {
		releaseBuilder(ctx, c, out)
	}
	return err
}

// EnsureKeepingBuilder builds any missing base and independent inmate images
// and composes the final box image, leaving the isolator's builder running
// when `started` is true so callers (such as `prison up`) can immediately pack
// the rootfs disk without rebooting the builder VM.
func EnsureKeepingBuilder(
	ctx context.Context, c imageBuilder, plan *Plan, out io.Writer,
) (bool, error) {
	if out == nil {
		out = io.Discard
	}
	if plan.Final != "" {
		present, err := c.ImageExists(ctx, plan.Final)
		if err != nil {
			return false, fmt.Errorf("cannot look up image %s: %w", plan.Final, err)
		}
		if present {
			return false, nil
		}
	}
	if len(plan.Steps) == 0 {
		return false, nil
	}

	started := false

	// 1. Ensure the base image exists first because every inmate builds on it.
	baseStep := plan.Steps[0]
	basePresent := false
	if baseStep.Tag != plan.Final {
		var err error
		basePresent, err = c.ImageExists(ctx, baseStep.Tag)
		if err != nil {
			return false, fmt.Errorf("cannot look up image %s: %w", baseStep.Tag, err)
		}
	}
	if !basePresent {
		if isBaseStep(baseStep) &&
			!contextHasGuestBinary(baseStep.Context, guestBinaryName) {
			return false, fmt.Errorf(
				"the base image has no guest binary. Run `make build`")
		}
		fmt.Fprintf(out, "building  %s (%s)\n", baseStep.Tag, baseStep.Description)
		started = true
		if err := buildStep(ctx, c, baseStep, out); err != nil {
			return started, err
		}
	}

	// 2. Build any missing independent inmate layers (in parallel when >1).
	var missingInmates []Step
	for _, step := range plan.Steps[1:] {
		present, err := c.ImageExists(ctx, step.Tag)
		if err != nil {
			return started, fmt.Errorf("cannot look up image %s: %w", step.Tag, err)
		}
		if !present {
			missingInmates = append(missingInmates, step)
		}
	}
	if len(missingInmates) == 1 {
		step := missingInmates[0]
		fmt.Fprintf(out, "building  %s (%s)\n", step.Tag, step.Description)
		started = true
		if err := buildStep(ctx, c, step, out); err != nil {
			return started, err
		}
	} else if len(missingInmates) > 1 {
		started = true
		if err := buildStepsParallel(ctx, c, missingInmates, out); err != nil {
			return started, err
		}
	}

	// 3. Compose the final box image from base + independent inmate layers.
	if plan.Compose != nil {
		label := "inmates"
		if len(plan.Compose.InmateTags) == 1 {
			label = "inmate"
		}
		fmt.Fprintf(out, "composing %s (%d %s)\n",
			plan.Compose.Tag, len(plan.Compose.InmateTags), label)
		if err := c.ComposeImage(ctx, plan.Compose.Tag, plan.Compose.BaseTag,
			plan.Compose.InmateTags); err != nil {
			return started, fmt.Errorf("cannot compose %s: %w", plan.Compose.Tag, err)
		}
	}
	return started, nil
}

func buildStepsParallel(
	ctx context.Context, c imageBuilder, steps []Step, out io.Writer,
) error {
	buildCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	safeOut := &syncWriter{w: out}
	sem := make(chan struct{}, maxParallelInmateBuilds)
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error

	for _, step := range steps {
		sem <- struct{}{}
		errMu.Lock()
		failed := firstErr != nil
		errMu.Unlock()
		if failed {
			<-sem
			break
		}
		wg.Add(1)
		go func(s Step) {
			defer wg.Done()
			defer func() { <-sem }()
			fmt.Fprintf(safeOut, "building  %s (%s)\n", s.Tag, s.Description)
			if err := buildStep(buildCtx, c, s, safeOut); err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				errMu.Unlock()
			}
		}(step)
	}
	wg.Wait()
	return firstErr
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// releaseBuilder ignores cancellation so that an interrupted build still
// releases the builder.
func releaseBuilder(ctx context.Context, c imageBuilder, out io.Writer) {
	err := c.ReleaseBuilder(context.WithoutCancel(ctx))
	if err != nil {
		fmt.Fprintf(out, "note      cannot stop the image builder: %v\n", err)
	}
}

func buildStep(
	ctx context.Context, c imageBuilder, step Step, out io.Writer,
) error {
	directory, err := os.MkdirTemp("", "prison-build-")
	if err != nil {
		return fmt.Errorf("cannot create a build directory for %s: %w",
			step.Tag, err)
	}
	defer os.RemoveAll(directory)
	if err := ExtractFS(step.Context, directory); err != nil {
		return fmt.Errorf("cannot write the build context for %s: %w",
			step.Tag, err)
	}
	err = c.Build(ctx, isolator.BuildSpec{
		Tag:        step.Tag,
		Context:    directory,
		Dockerfile: step.Dockerfile,
		Args:       step.Args,
		NoCache:    step.NoCache,
		Output:     out,
	})
	if err != nil {
		return fmt.Errorf("cannot build %s: %w", step.Tag, err)
	}
	return nil
}

func ExtractFS(source fs.FS, destination string) error {
	if err := os.MkdirAll(destination, contextDirectoryMode); err != nil {
		return fmt.Errorf("cannot create %s: %w", destination, err)
	}
	return fs.WalkDir(source, ".", func(
		name string, entry fs.DirEntry, err error,
	) error {
		if err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if plugin.IgnoredTreeNames[entry.Name()] {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		target := filepath.Join(destination, filepath.FromSlash(name))
		if entry.IsDir() {
			if err := os.MkdirAll(target, contextDirectoryMode); err != nil {
				return fmt.Errorf("cannot create %s: %w", target, err)
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		return copyFile(source, name, target)
	})
}

func copyFile(source fs.FS, name, target string) error {
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, contextDirectoryMode); err != nil {
		return fmt.Errorf("cannot create %s: %w", parent, err)
	}
	reader, err := source.Open(name)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", name, err)
	}
	defer reader.Close()
	writer, err := os.OpenFile(
		target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, contextFileMode)
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", target, err)
	}
	if _, err := io.Copy(writer, reader); err != nil {
		writer.Close()
		return fmt.Errorf("cannot write %s: %w", target, err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("cannot write %s: %w", target, err)
	}
	return nil
}
