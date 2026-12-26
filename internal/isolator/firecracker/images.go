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

	"prison/internal/fstree"
	"prison/internal/isolator"
	"prison/internal/isolator/vmdriver"
)

const (
	buildctlBinary      = "buildctl"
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
    truncate -s "$((size * 13 / 10 + 512))M" /out/` + vmdriver.BoxDiskFile + ` && \
    mkfs.ext4 -q -F -d /rootfs /out/` + vmdriver.BoxDiskFile + `
FROM scratch
COPY --from=packer /out/` + vmdriver.BoxDiskFile + ` /
`

func (driver *Driver) Build(
	ctx context.Context, spec isolator.BuildSpec,
) error {
	if err := driver.vm.RequireStateDirectory(); err != nil {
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

	unlock, err := driver.vm.ImageStore().LockImage(spec.Tag)
	if err != nil {
		return err
	}
	defer unlock()

	workDir, partial, err := driver.vm.CreateBuildWorkDir(spec.Tag)
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	arguments, err := vmdriver.BuildctlArgs(spec, vmdriver.BuildctlOptions{
		Address:    address,
		ContextDir: contextDir,
		LayoutDest: partial,
		Store:      driver.vm.ImageStore(),
		CacheArgs: func(dockerfilePath string, names, contexts []string) []string {
			return driver.buildCacheArguments(
				spec, contextDir, dockerfilePath, names, contexts)
		},
	})
	if err != nil {
		return err
	}
	output := spec.Output
	if output == nil {
		output = os.Stderr
	}
	if err := driver.runBuild(ctx, arguments, output, spec.Tag); err != nil {
		return err
	}
	return driver.vm.ImageStore().CommitLayoutLocked(
		spec.Tag, partial, vmdriver.BoxDiskFile)
}

func (driver *Driver) ensureDisk(
	ctx context.Context, tag string, output io.Writer,
) (string, error) {
	return driver.vm.EnsureDisk(ctx, tag, func(work string) (string, error) {
		address, err := driver.builderAddress()
		if err != nil {
			return "", err
		}
		dockerfile := filepath.Join(work, vmdriver.DefaultDockerfile)
		content := fmt.Sprintf(packDockerfile, tag)
		if err := os.WriteFile(dockerfile, []byte(content), 0o644); err != nil {
			return "", fmt.Errorf("cannot write %s: %w", dockerfile, err)
		}
		contexts, err := driver.vm.ImageStore().NamedImageContexts([]string{tag}, nil)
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
		return filepath.Join(exported, vmdriver.BoxDiskFile), nil
	})
}

func (driver *Driver) runBuild(
	ctx context.Context, arguments []string, output io.Writer, tag string,
) error {
	status, err := driver.run(ctx, vmdriver.Command{
		Name:      buildctlBinary,
		Arguments: arguments,
		Stdout:    output,
		Stderr:    output,
	})
	if err != nil {
		return fmt.Errorf("cannot run `buildctl`: %w", err)
	}
	if status != 0 {
		return fmt.Errorf("cannot build image %s", tag)
	}
	return nil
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
