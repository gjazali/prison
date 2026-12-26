package vmdriver

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"prison/internal/isolator"
	"prison/internal/ocilayout"
)

func (core *Core[R]) ImageExists(
	ctx context.Context, tag string,
) (bool, error) {
	if err := core.RequireStateDirectory(); err != nil {
		return false, err
	}
	return core.ImageStore().Exists(tag)
}

func (core *Core[R]) ListImages(ctx context.Context) ([]string, error) {
	if err := core.RequireStateDirectory(); err != nil {
		return nil, err
	}
	return core.ImageStore().List()
}

func (core *Core[R]) DeleteImage(ctx context.Context, tag string) error {
	if err := core.RequireStateDirectory(); err != nil {
		return err
	}
	return core.ImageStore().Delete(tag)
}

func (core *Core[R]) ComposeImage(
	ctx context.Context, tag, baseTag string, inmateTags []string,
) error {
	if err := core.RequireStateDirectory(); err != nil {
		return err
	}
	return core.ImageStore().Compose(tag, baseTag, inmateTags, BoxDiskFile)
}

// CreateBuildWorkDir creates a staging directory under the image directory for
// `tag` and returns its path and the OCI layout output path.
func (core *Core[R]) CreateBuildWorkDir(tag string) (string, string, error) {
	if err := core.RequireStateDirectory(); err != nil {
		return "", "", err
	}
	if err := ocilayout.ValidateTag(tag); err != nil {
		return "", "", err
	}
	imageDir := core.ImageDirectory(tag)
	if err := os.MkdirAll(imageDir, 0o700); err != nil {
		return "", "", fmt.Errorf("cannot create %s: %w", imageDir, err)
	}
	workDir, err := os.MkdirTemp(imageDir, "build-*")
	if err != nil {
		return "", "", fmt.Errorf("cannot create staging directory for %s: %w",
			tag, err)
	}
	return workDir, filepath.Join(workDir, ocilayout.LayoutDirectory), nil
}

// EnsureDisk serializes lazy `rootfs.ext4` packing for `tag` across callers.
// `pack` receives a temporary working directory under the image directory and
// returns the packed disk file path to move into place.
func (core *Core[R]) EnsureDisk(
	ctx context.Context,
	tag string,
	pack func(workDir string) (string, error),
) (string, error) {
	if err := core.RequireStateDirectory(); err != nil {
		return "", err
	}
	if err := ocilayout.ValidateTag(tag); err != nil {
		return "", err
	}
	disk := core.DiskPath(tag)
	if _, err := os.Stat(disk); err == nil {
		return disk, nil
	}
	unlock, err := core.ImageStore().LockImage(tag)
	if err != nil {
		return "", err
	}
	defer unlock()
	if _, err := os.Stat(disk); err == nil {
		return disk, nil
	}
	present, err := core.ImageExists(ctx, tag)
	if err != nil {
		return "", err
	}
	if !present {
		return "", fmt.Errorf("image %s does not exist. Run `prison build`", tag)
	}
	workDir, err := os.MkdirTemp(core.ImageDirectory(tag), "pack-*")
	if err != nil {
		return "", fmt.Errorf("cannot create a pack directory: %w", err)
	}
	defer os.RemoveAll(workDir)
	packedPath, err := pack(workDir)
	if err != nil {
		return "", err
	}
	if err := os.Rename(packedPath, disk); err != nil {
		return "", fmt.Errorf("cannot store the disk of %s: %w", tag, err)
	}
	return disk, nil
}

type BuildctlOptions struct {
	Address       string
	ContextDir    string
	LayoutDest    string
	UseSlashPaths bool
	Store         ocilayout.Store
	LayoutPathFor func(tag string) string
	CacheArgs     func(dockerfilePath string, sortedArgNames, namedContexts []string) []string
}

func BuildctlArgs(
	spec isolator.BuildSpec, opts BuildctlOptions,
) ([]string, error) {
	dockerfile := spec.Dockerfile
	if dockerfile == "" {
		dockerfile = DefaultDockerfile
	}
	cleanDockerfile := path.Clean(filepath.ToSlash(dockerfile))
	if strings.HasPrefix(cleanDockerfile, "/") ||
		cleanDockerfile == "." || cleanDockerfile == ".." ||
		strings.HasPrefix(cleanDockerfile, "../") {
		return nil, fmt.Errorf("dockerfile path %q escapes the build context",
			dockerfile)
	}
	var dockerfileDir, dockerfileName, dockerfileFull string
	if opts.UseSlashPaths {
		dockerfileDir = path.Clean(opts.ContextDir)
		if dir := path.Dir(cleanDockerfile); dir != "." {
			dockerfileDir = path.Join(dockerfileDir, dir)
		}
		dockerfileName = path.Base(cleanDockerfile)
		dockerfileFull = path.Join(dockerfileDir, dockerfileName)
	} else {
		dockerfileFull = filepath.Join(opts.ContextDir,
			filepath.FromSlash(cleanDockerfile))
		dockerfileDir = filepath.Dir(dockerfileFull)
		dockerfileName = filepath.Base(dockerfileFull)
	}

	names := make([]string, 0, len(spec.Args))
	for name := range spec.Args {
		names = append(names, name)
	}
	sort.Strings(names)
	argFlags := make([]string, 0, len(names)*2)
	values := make([]string, 0, len(names))
	for _, name := range names {
		argFlags = append(argFlags,
			"--opt", "build-arg:"+name+"="+spec.Args[name])
		values = append(values, spec.Args[name])
	}
	contexts, err := opts.Store.NamedImageContexts(values, opts.LayoutPathFor)
	if err != nil {
		return nil, err
	}

	arguments := []string{
		"--addr", opts.Address,
		"build", "--progress", "plain",
		"--frontend", "dockerfile.v0",
		"--local", "context=" + opts.ContextDir,
		"--local", "dockerfile=" + dockerfileDir,
		"--opt", "filename=" + dockerfileName,
	}
	if spec.NoCache {
		arguments = append(arguments, "--no-cache")
	} else if opts.CacheArgs != nil {
		arguments = append(arguments,
			opts.CacheArgs(dockerfileFull, names, contexts)...)
	}
	arguments = append(arguments, argFlags...)
	arguments = append(arguments, contexts...)
	arguments = append(arguments,
		"--output",
		"type=oci,tar=false,compression=uncompressed,dest="+opts.LayoutDest+",name="+spec.Tag,
	)
	return arguments, nil
}
