package firecracker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"prison/internal/fstree"
	"prison/internal/isolator"
	"prison/internal/ocilayout"
)

const (
	buildctlBinary      = "buildctl"
	diskFileName        = "rootfs.ext4"
	defaultDockerfile   = "Dockerfile"
	builderHostVariable = "BUILDKIT_HOST"
	buildCacheVariable  = "PRISON_BUILDKIT_CACHE_DIR"
)

// packDockerfile packs an image into an ext4 disk. `mkfs.ext4` runs as root
// in the build so that the disk keeps the file owners.
const packDockerfile = `FROM %s AS rootfs
FROM alpine:3.22 AS packer
RUN apk add --no-cache e2fsprogs
RUN --mount=type=bind,from=rootfs,target=/rootfs \
    size="$(du -sm /rootfs | cut -f1)" && \
    mkdir /out && \
    truncate -s "$((size * 13 / 10 + 512))M" /out/` + diskFileName + ` && \
    mkfs.ext4 -q -F -d /rootfs /out/` + diskFileName + `
FROM scratch
COPY --from=packer /out/` + diskFileName + ` /
`

func (driver *Driver) imageStore() ocilayout.Store {
	return ocilayout.Store{Root: filepath.Join(driver.stateDirectory, "images")}
}

func (driver *Driver) imageDirectory(tag string) string {
	return driver.imageStore().ImageDir(tag)
}

func (driver *Driver) layoutPath(tag string) string {
	return driver.imageStore().LayoutPath(tag)
}

func (driver *Driver) diskPath(tag string) string {
	return driver.imageStore().DiskPath(tag, diskFileName)
}

func (driver *Driver) requireStateDirectory() error {
	if driver.stateDirectory == "" {
		return errors.New("the aws-firecracker isolator has no state directory")
	}
	return nil
}

func (driver *Driver) ImageExists(
	ctx context.Context, tag string,
) (bool, error) {
	if err := driver.requireStateDirectory(); err != nil {
		return false, err
	}
	return driver.imageStore().Exists(tag)
}

func (driver *Driver) ListImages(ctx context.Context) ([]string, error) {
	if err := driver.requireStateDirectory(); err != nil {
		return nil, err
	}
	return driver.imageStore().List()
}

func (driver *Driver) DeleteImage(ctx context.Context, tag string) error {
	if err := driver.requireStateDirectory(); err != nil {
		return err
	}
	return driver.imageStore().Delete(tag)
}

func (driver *Driver) Build(
	ctx context.Context, spec isolator.BuildSpec) error {
	if err := driver.requireStateDirectory(); err != nil {
		return err
	}
	address, err := driver.builderAddress()
	if err != nil {
		return err
	}
	contextDir := spec.Context
	if spec.ContextFS != nil {
		stagedDir, err := os.MkdirTemp("", "prison-build-")
		if err != nil {
			return fmt.Errorf("cannot create a build directory for %s: %w",
				spec.Tag, err)
		}
		defer os.RemoveAll(stagedDir)
		if err := fstree.ExtractFS(spec.ContextFS, stagedDir); err != nil {
			return fmt.Errorf("cannot write the build context for %s: %w",
				spec.Tag, err)
		}
		contextDir = stagedDir
	}
	if contextDir == "" {
		return fmt.Errorf("build context for %s is empty", spec.Tag)
	}

	unlock, err := driver.imageStore().LockImage(spec.Tag)
	if err != nil {
		return err
	}
	defer unlock()

	dockerfile := spec.Dockerfile
	if dockerfile == "" {
		dockerfile = defaultDockerfile
	}
	dockerfilePath := filepath.Join(contextDir, dockerfile)
	names := make([]string, 0, len(spec.Args))
	values := make([]string, 0, len(spec.Args))
	for name := range spec.Args {
		names = append(names, name)
	}
	sort.Strings(names)
	argFlags := make([]string, 0, len(names)*2)
	for _, name := range names {
		argFlags = append(argFlags,
			"--opt", "build-arg:"+name+"="+spec.Args[name])
		values = append(values, spec.Args[name])
	}
	contexts, err := driver.localImageContexts(values)
	if err != nil {
		return err
	}

	arguments := []string{
		"--addr", address, "build", "--progress", "plain",
		"--frontend", "dockerfile.v0",
		"--local", "context=" + contextDir,
		"--local", "dockerfile=" + filepath.Dir(dockerfilePath),
		"--opt", "filename=" + filepath.Base(dockerfilePath),
	}
	if spec.NoCache {
		arguments = append(arguments, "--no-cache")
	} else {
		arguments = append(arguments,
			driver.buildCacheArguments(spec, contextDir, dockerfilePath,
				names, contexts)...)
	}
	arguments = append(arguments, argFlags...)
	arguments = append(arguments, contexts...)

	imageDir := driver.imageDirectory(spec.Tag)
	if err := os.MkdirAll(imageDir, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", imageDir, err)
	}
	workDir, err := os.MkdirTemp(imageDir, "build-*")
	if err != nil {
		return fmt.Errorf("cannot create staging directory for %s: %w",
			spec.Tag, err)
	}
	defer os.RemoveAll(workDir)
	partial := filepath.Join(workDir, ocilayout.LayoutDirectory)

	arguments = append(arguments, "--output",
		"type=oci,tar=false,compression=uncompressed,dest="+partial+",name="+spec.Tag)
	output := spec.Output
	if output == nil {
		output = os.Stderr
	}
	if err := driver.runBuild(ctx, arguments, output, spec.Tag); err != nil {
		return err
	}
	return driver.imageStore().CommitLayoutLocked(
		spec.Tag, partial, diskFileName)
}

func (driver *Driver) ComposeImage(
	ctx context.Context, tag, baseTag string, inmateTags []string,
) error {
	if err := driver.requireStateDirectory(); err != nil {
		return err
	}
	return driver.imageStore().Compose(tag, baseTag, inmateTags, diskFileName)
}

// ReleaseBuilder leaves the BuildKit daemon running because the user owns
// it.
func (driver *Driver) ReleaseBuilder(ctx context.Context) error {
	return nil
}

// DeleteBuilder leaves the BuildKit daemon untouched because the user owns it.
func (driver *Driver) DeleteBuilder(ctx context.Context) (bool, error) {
	return false, nil
}

func (driver *Driver) ensureDisk(
	ctx context.Context, tag string, output io.Writer,
) (string, error) {
	disk := driver.diskPath(tag)
	if _, err := os.Stat(disk); err == nil {
		return disk, nil
	}
	unlock, err := driver.imageStore().LockImage(tag)
	if err != nil {
		return "", err
	}
	defer unlock()
	if _, err := os.Stat(disk); err == nil {
		return disk, nil
	}
	present, err := driver.ImageExists(ctx, tag)
	if err != nil {
		return "", err
	}
	if !present {
		return "", fmt.Errorf("image %s does not exist. Run `prison build`",
			tag)
	}
	address, err := driver.builderAddress()
	if err != nil {
		return "", err
	}
	work, err := os.MkdirTemp(driver.imageDirectory(tag), "pack-")
	if err != nil {
		return "", fmt.Errorf("cannot create a pack directory: %w", err)
	}
	defer os.RemoveAll(work)
	dockerfile := filepath.Join(work, defaultDockerfile)
	content := fmt.Sprintf(packDockerfile, tag)
	if err := os.WriteFile(dockerfile, []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("cannot write %s: %w", dockerfile, err)
	}
	contexts, err := driver.localImageContexts([]string{tag})
	if err != nil {
		return "", err
	}
	exported := filepath.Join(work, "out")
	arguments := append([]string{
		"--addr", address, "build", "--progress", "plain",
		"--frontend", "dockerfile.v0",
		"--local", "context=" + work,
		"--local", "dockerfile=" + work,
	}, contexts...)
	arguments = append(arguments,
		"--output", "type=local,dest="+exported)
	if err := driver.runBuild(ctx, arguments, output, tag); err != nil {
		return "", err
	}
	if err := os.Rename(filepath.Join(exported, diskFileName),
		disk); err != nil {
		return "", fmt.Errorf("cannot store the disk of %s: %w", tag, err)
	}
	return disk, nil
}

func (driver *Driver) runBuild(
	ctx context.Context, arguments []string, output io.Writer, tag string,
) error {
	status, err := driver.run(ctx, hostCommand{
		name:      buildctlBinary,
		arguments: arguments,
		stdout:    output,
		stderr:    output,
	})
	if err != nil {
		return fmt.Errorf("cannot run `buildctl`: %w", err)
	}
	if status != 0 {
		return fmt.Errorf("cannot build image %s", tag)
	}
	return nil
}

// localImageContexts lets a Dockerfile use a stored image in `FROM` through
// BuildKit named contexts.
func (driver *Driver) localImageContexts(values []string) ([]string, error) {
	return driver.imageStore().NamedImageContexts(values, nil)
}

func (driver *Driver) buildCacheArguments(
	spec isolator.BuildSpec,
	contextDir, dockerfilePath string,
	sortedArgNames, namedContexts []string,
) []string {
	cacheRoot := driver.getenv(buildCacheVariable)
	if cacheRoot == "" {
		return nil
	}
	content, err := os.ReadFile(dockerfilePath)
	if err != nil {
		return nil
	}
	hasher := sha256.New()
	writeCacheField(hasher, "dockerfile", content)
	for _, name := range sortedArgNames {
		writeCacheField(hasher, "arg:"+name, []byte(spec.Args[name]))
	}
	for _, entry := range namedContexts {
		writeCacheField(hasher, "context", []byte(entry))
	}
	if err := hashDirectoryTree(hasher, contextDir); err != nil {
		return nil
	}
	digest := hasher.Sum(nil)
	cacheDirectory := filepath.Join(cacheRoot,
		hex.EncodeToString(digest[:8]))
	if driver.fileExists(filepath.Join(cacheDirectory, "index.json")) {
		return []string{
			"--import-cache", "type=local,src=" + cacheDirectory,
		}
	}
	return []string{
		"--export-cache", "type=local,dest=" + cacheDirectory + ",mode=max",
	}
}

func writeCacheField(w io.Writer, label string, value []byte) {
	fmt.Fprintf(w, "%s:%d:", label, len(value))
	_, _ = w.Write(value)
	_, _ = w.Write([]byte{'\n'})
}

func hashDirectoryTree(w io.Writer, root string) error {
	return filepath.WalkDir(root, func(
		current string, entry fs.DirEntry, err error,
	) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		key := filepath.ToSlash(relative)
		mode := info.Mode()
		switch {
		case mode.IsDir():
			writeCacheField(w, "dir:"+key, nil)
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(current)
			if err != nil {
				return err
			}
			writeCacheField(w, "link:"+key, []byte(target))
		case mode.IsRegular():
			if err := hashRegularFile(w, current, key, info); err != nil {
				return err
			}
		}
		return nil
	})
}

func hashRegularFile(w io.Writer, path, key string, info fs.FileInfo) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	fmt.Fprintf(w, "file:%s:%04o:%d:", key, info.Mode().Perm(), info.Size())
	if _, err := io.Copy(w, file); err != nil {
		return err
	}
	_, _ = w.Write([]byte{'\n'})
	return nil
}

func (driver *Driver) builderAddress() (string, error) {
	if address := driver.getenv(builderHostVariable); address != "" {
		return address, nil
	}
	var candidates []string
	runtimeDirectory := driver.getenv("XDG_RUNTIME_DIR")
	if runtimeDirectory != "" {
		candidates = append(candidates,
			filepath.Join(runtimeDirectory, "buildkit", "buildkitd.sock"))
	}
	candidates = append(candidates, "/run/buildkit/buildkitd.sock")
	for _, candidate := range candidates {
		if driver.fileExists(candidate) {
			return "unix://" + candidate, nil
		}
	}
	return "", errors.New("no BuildKit daemon found. Start `buildkitd` " +
		"or set `BUILDKIT_HOST`")
}
