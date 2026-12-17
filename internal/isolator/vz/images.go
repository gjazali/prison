package vz

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/image"
	"prison/internal/isolator"
	"prison/internal/isolator/machineclient"
	"prison/internal/isolator/ocilayout"
	"prison/internal/machine"
)

const (
	partialSuffix            = ".partial"
	defaultDockerfile        = "Dockerfile"
	builderCommandPath       = "/usr/local/bin/prison-builder"
	builderCacheDisk         = "cache.ext4"
	builderCacheBytes        = 32 << 30 // 32 GiB sparse ext4 cache disk
	builderCPUs              = 4
	builderMemoryMiB         = 2048
	guestImagesMount         = "/mnt/images"
	guestStagingMount        = "/mnt/staging"
	buildkitSocketInVM       = "unix:///run/buildkit/buildkitd.sock"
	buildkitReadyTimeout     = 60 * time.Second
	builderInitrdBootCmdLine = "console=hvc0 rdinit=" + guestInitPath + " reboot=k panic=1 rw -- init --machine"
)

var buildJobCounter atomic.Uint64

func (driver *Driver) imagesDirectory() string {
	return filepath.Join(driver.stateDirectory, "images")
}

func (driver *Driver) imageDirectory(tag string) string {
	return filepath.Join(driver.imagesDirectory(), ocilayout.EscapeTag(tag))
}

func (driver *Driver) layoutPath(tag string) string {
	return filepath.Join(driver.imageDirectory(tag), ocilayout.LayoutDirectory)
}

func (driver *Driver) diskPath(tag string) string {
	return filepath.Join(driver.imageDirectory(tag), boxDiskFile)
}

func (driver *Driver) builderDirectory() string {
	return filepath.Join(driver.stateDirectory, "builder")
}

func (driver *Driver) builderStagingDirectory() string {
	return filepath.Join(driver.builderDirectory(), "staging")
}

func (driver *Driver) ImageExists(ctx context.Context, tag string) (bool, error) {
	if err := driver.requireStateDirectory(); err != nil {
		return false, err
	}
	_, err := os.Stat(filepath.Join(driver.layoutPath(tag), "index.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (driver *Driver) ListImages(ctx context.Context) ([]string, error) {
	if err := driver.requireStateDirectory(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(driver.imagesDirectory())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot list images: %w", err)
	}
	seen := make(map[string]bool, len(entries))
	images := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		directory := filepath.Join(driver.imagesDirectory(), entry.Name())
		if _, err := os.Stat(filepath.Join(directory, ocilayout.LayoutDirectory, "index.json")); err != nil {
			continue
		}
		tag := ocilayout.StoredImageTag(directory, entry.Name())
		if tag == "" || seen[tag] {
			continue
		}
		seen[tag] = true
		images = append(images, tag)
	}
	sort.Strings(images)
	return images, nil
}

func (driver *Driver) DeleteImage(ctx context.Context, tag string) error {
	if err := driver.requireStateDirectory(); err != nil {
		return err
	}
	if err := os.RemoveAll(driver.imageDirectory(tag)); err != nil {
		return fmt.Errorf("cannot delete image %s: %w", tag, err)
	}
	return nil
}

func (driver *Driver) lockBuilder() (func(), error) {
	dir := driver.builderDirectory()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", dir, err)
	}
	lockPath := filepath.Join(dir, ".lock")
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", lockPath, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		file.Close()
		return nil, fmt.Errorf("cannot lock %s: %w", lockPath, err)
	}
	return func() { file.Close() }, nil
}

func (driver *Driver) ensureBuilderRunning(ctx context.Context) (string, error) {
	unlock, err := driver.lockBuilder()
	if err != nil {
		return "", err
	}
	defer unlock()

	vsockPath, err := driver.builderSocketPath()
	if err != nil {
		return "", err
	}
	builderDir := driver.builderDirectory()
	for _, dir := range []string{driver.imagesDirectory(), driver.builderStagingDirectory()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("cannot create %s: %w", dir, err)
		}
	}

	if driver.processForDirectory(builderDir) != 0 {
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := machineclient.Ask(pingCtx, vsockPath, machine.OperationPing)
		cancel()
		if err == nil {
			return vsockPath, nil
		}
		_ = driver.stopDirectoryVM(ctx, "image builder", builderDir, vsockPath)
	}

	helper, err := driver.helperPath()
	if err != nil {
		return "", err
	}
	kernel, err := driver.ensureKernelPath(ctx)
	if err != nil {
		return "", err
	}
	initrd, err := driver.ensureBuilderInitrdPath(ctx)
	if err != nil {
		return "", err
	}

	cachePath := filepath.Join(builderDir, builderCacheDisk)
	if !driver.fileExists(cachePath) {
		cacheFile, err := os.OpenFile(cachePath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return "", fmt.Errorf("cannot create builder cache disk: %w", err)
		}
		if err := cacheFile.Truncate(builderCacheBytes); err != nil {
			cacheFile.Close()
			os.Remove(cachePath)
			return "", fmt.Errorf("cannot size builder cache disk: %w", err)
		}
		cacheFile.Close()
	}

	configDisk, err := machine.EncodeConfig(machine.Config{
		Hostname:        "prison-builder",
		Command:         []string{builderCommandPath},
		DisableFirewall: true,
		Mounts: []machine.Mount{
			{Tag: "images", Source: driver.imagesDirectory(), Target: guestImagesMount},
			{Tag: "staging", Source: driver.builderStagingDirectory(), Target: guestStagingMount},
		},
	})
	if err != nil {
		return "", err
	}
	configDiskPath := filepath.Join(builderDir, configDiskFile)
	if err := os.WriteFile(configDiskPath, configDisk, 0o600); err != nil {
		return "", fmt.Errorf("cannot write builder config disk: %w", err)
	}

	logPath := filepath.Join(builderDir, consoleLogFile)
	readyPath := filepath.Join(builderDir, readyMarkerFile)
	os.Remove(vsockPath)
	os.Remove(readyPath)

	padDiskPath := filepath.Join(builderDir, "pad.disk")
	if err := os.WriteFile(padDiskPath, make([]byte, 4096), 0o600); err != nil {
		return "", fmt.Errorf("cannot write builder pad disk: %w", err)
	}

	// Attach `pad.disk` at /dev/vda, `config.disk` at /dev/vdb
	// (`machine.ConfigDevice`), and `cache.ext4` at /dev/vdc while booting from
	// initramfs.
	vmDoc := vzConfigDocument{
		CPUs:           builderCPUs,
		MemoryMiB:      builderMemoryMiB,
		KernelPath:     kernel,
		InitrdPath:     initrd,
		CommandLine:    builderInitrdBootCmdLine,
		ConsoleLogPath: logPath,
		Disks: []vzDiskSpec{
			{Path: padDiskPath, ReadOnly: true},
			{Path: configDiskPath, ReadOnly: true},
			{Path: cachePath, ReadOnly: false},
		},
		Shares: []vzShareSpec{
			{Tag: "images", Path: driver.imagesDirectory(), ReadOnly: false},
			{Tag: "staging", Path: driver.builderStagingDirectory(), ReadOnly: false},
		},
		VsockPath: vsockPath,
		EnableNAT: true,
		ReadyFile: readyPath,
	}
	vmBytes, _ := json.MarshalIndent(vmDoc, "", "  ")
	vmConfigPath := filepath.Join(builderDir, vmConfigFile)
	if err := os.WriteFile(vmConfigPath, vmBytes, 0o600); err != nil {
		return "", err
	}

	consoleFile, err := os.Create(logPath)
	if err != nil {
		return "", err
	}
	defer consoleFile.Close()

	exited, terminate, err := spawnDetachedVM(helper, vmConfigPath, filepath.Join(builderDir, processFile), consoleFile)
	if err != nil {
		return "", err
	}
	if err := driver.waitForAgent(ctx, "image builder", vsockPath, exited,
		func() string { return readLogTail(logPath) }); err != nil {
		terminate()
		_ = os.Remove(vsockPath)
		_ = os.Remove(readyPath)
		return "", err
	}
	if err := driver.waitForBuildKitDaemon(ctx, vsockPath, logPath); err != nil {
		terminate()
		_ = os.Remove(vsockPath)
		_ = os.Remove(readyPath)
		return "", err
	}
	return vsockPath, nil
}

func (driver *Driver) waitForBuildKitDaemon(ctx context.Context, vsockPath, logPath string) error {
	deadline := time.Now().Add(buildkitReadyTimeout)
	for {
		status, err := machineclient.Exec(ctx, vsockPath, isolator.ExecSpec{
			Box:     "prison-builder",
			Command: []string{"test", "-S", "/run/buildkit/buildkitd.sock"},
			UID:     0,
			GID:     0,
			Stdout:  io.Discard,
			Stderr:  io.Discard,
		})
		if err == nil && status == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("BuildKit daemon in builder VM did not become ready%s",
				readLogTail(logPath))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (driver *Driver) Build(ctx context.Context, spec isolator.BuildSpec) error {
	if err := driver.requireStateDirectory(); err != nil {
		return err
	}
	vsockPath, err := driver.ensureBuilderRunning(ctx)
	if err != nil {
		return err
	}

	jobID := fmt.Sprintf("job-%d-%d", os.Getpid(), buildJobCounter.Add(1))
	hostJobDir := filepath.Join(driver.builderStagingDirectory(), jobID)
	hostContextDir := filepath.Join(hostJobDir, "context")
	if err := image.ExtractFS(os.DirFS(spec.Context), hostContextDir); err != nil {
		os.RemoveAll(hostJobDir)
		return fmt.Errorf("cannot stage build context for %s: %w", spec.Tag, err)
	}
	defer os.RemoveAll(hostJobDir)

	escaped := ocilayout.EscapeTag(spec.Tag)
	hostImageDir := driver.imageDirectory(spec.Tag)
	if err := os.MkdirAll(hostImageDir, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", hostImageDir, err)
	}
	hostLayoutPartial := driver.layoutPath(spec.Tag) + partialSuffix
	_ = os.RemoveAll(hostLayoutPartial)

	guestContextDir := guestStagingMount + "/" + jobID + "/context"
	guestLayoutPartial := guestImagesMount + "/" + escaped + "/" + ocilayout.LayoutDirectory + partialSuffix

	buildctlArgs, err := driver.builderBuildctlArguments(spec, guestContextDir, guestLayoutPartial)
	if err != nil {
		return err
	}

	output := spec.Output
	if output == nil {
		output = os.Stderr
	}
	status, err := machineclient.Exec(ctx, vsockPath, isolator.ExecSpec{
		Box:     "prison-builder",
		Command: append([]string{"buildctl"}, buildctlArgs...),
		UID:     0,
		GID:     0,
		Stdout:  output,
		Stderr:  output,
	})
	if err != nil || status != 0 {
		_ = os.RemoveAll(hostLayoutPartial)
		if err != nil {
			return fmt.Errorf("cannot build image %s: %w", spec.Tag, err)
		}
		return fmt.Errorf("cannot build image %s", spec.Tag)
	}

	if _, err := ocilayout.LayoutDigest(hostLayoutPartial); err != nil {
		_ = os.RemoveAll(hostLayoutPartial)
		return err
	}

	layout := driver.layoutPath(spec.Tag)
	if err := os.RemoveAll(layout); err != nil {
		return fmt.Errorf("cannot replace %s: %w", layout, err)
	}
	if err := os.Rename(hostLayoutPartial, layout); err != nil {
		return fmt.Errorf("cannot store OCI layout for %s: %w", spec.Tag, err)
	}
	_ = os.WriteFile(filepath.Join(hostImageDir, ocilayout.TagFileName), []byte(spec.Tag+"\n"), 0o644)
	// Pack `rootfs.ext4` lazily in `ensureDisk` so intermediate layers and
	// unused `prison/base:*` images never store a redundant unpacked ext4 disk.
	return os.RemoveAll(driver.diskPath(spec.Tag))
}

// ComposeImage builds `tag` by stacking `baseTag` with each independent
// `inmateTags` delta layer in pure Go (hardlinking OCI blobs with zero copy).
func (driver *Driver) ComposeImage(
	ctx context.Context, tag, baseTag string, inmateTags []string,
) error {
	if err := driver.requireStateDirectory(); err != nil {
		return err
	}
	hostImageDir := driver.imageDirectory(tag)
	if err := os.MkdirAll(hostImageDir, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", hostImageDir, err)
	}
	hostLayoutPartial := driver.layoutPath(tag) + partialSuffix
	_ = os.RemoveAll(hostLayoutPartial)

	inmateLayouts := make([]string, len(inmateTags))
	for i, inmateTag := range inmateTags {
		inmateLayouts[i] = driver.layoutPath(inmateTag)
	}
	if err := ocilayout.Compose(hostLayoutPartial, tag, driver.layoutPath(baseTag), inmateLayouts); err != nil {
		_ = os.RemoveAll(hostLayoutPartial)
		return fmt.Errorf("cannot compose image %s: %w", tag, err)
	}

	layout := driver.layoutPath(tag)
	if err := os.RemoveAll(layout); err != nil {
		_ = os.RemoveAll(hostLayoutPartial)
		return fmt.Errorf("cannot replace %s: %w", layout, err)
	}
	if err := os.Rename(hostLayoutPartial, layout); err != nil {
		_ = os.RemoveAll(hostLayoutPartial)
		return fmt.Errorf("cannot store OCI layout for %s: %w", tag, err)
	}
	_ = os.WriteFile(filepath.Join(hostImageDir, ocilayout.TagFileName), []byte(tag+"\n"), 0o644)
	return os.RemoveAll(driver.diskPath(tag))
}

// ensureDisk lazily packs `rootfs.ext4` on first box creation for `tag`,
// matching `aws-firecracker` so intermediate layers never allocate disk images.
func (driver *Driver) ensureDisk(ctx context.Context, tag string, output io.Writer) (string, error) {
	disk := driver.diskPath(tag)
	if _, err := os.Stat(disk); err == nil {
		return disk, nil
	}
	present, err := driver.ImageExists(ctx, tag)
	if err != nil {
		return "", err
	}
	if !present {
		return "", fmt.Errorf("image %s does not exist. Run `prison build`", tag)
	}

	wasRunning := driver.processForDirectory(driver.builderDirectory()) != 0
	vsockPath, err := driver.ensureBuilderRunning(ctx)
	if err != nil {
		return "", err
	}
	if !wasRunning {
		defer func() { _ = driver.ReleaseBuilder(context.WithoutCancel(ctx)) }()
	}

	escaped := ocilayout.EscapeTag(tag)
	hostDiskPartial := disk + partialSuffix
	_ = os.RemoveAll(hostDiskPartial)

	guestLayout := guestImagesMount + "/" + escaped + "/" + ocilayout.LayoutDirectory
	guestDiskPartial := guestImagesMount + "/" + escaped + "/" + boxDiskFile + partialSuffix
	jobID := fmt.Sprintf("pack-%d-%d", os.Getpid(), buildJobCounter.Add(1))
	packScript := buildExt4PackScript(jobID, guestLayout, guestDiskPartial)

	if output == nil {
		output = os.Stderr
	}
	var packErrBuf bytes.Buffer
	packOut := io.MultiWriter(output, &packErrBuf)
	packStatus, err := machineclient.Exec(ctx, vsockPath, isolator.ExecSpec{
		Box:     "prison-builder",
		Command: []string{"/bin/sh", "-c", packScript},
		UID:     0,
		GID:     0,
		Stdout:  packOut,
		Stderr:  packOut,
	})
	if err != nil || packStatus != 0 {
		_ = os.RemoveAll(hostDiskPartial)
		if err != nil {
			return "", fmt.Errorf("cannot pack rootfs disk for %s: %w", tag, err)
		}
		return "", fmt.Errorf("cannot pack rootfs disk for %s", tag)
	}
	if err := os.Rename(hostDiskPartial, disk); err != nil {
		_ = os.RemoveAll(hostDiskPartial)
		return "", fmt.Errorf("cannot store rootfs disk for %s: %w", tag, err)
	}
	return disk, nil
}

func (driver *Driver) builderBuildctlArguments(
	spec isolator.BuildSpec, guestContextDir, guestLayoutDest string,
) ([]string, error) {
	dockerfile := spec.Dockerfile
	if dockerfile == "" {
		dockerfile = defaultDockerfile
	}
	cleanDockerfile := filepath.ToSlash(filepath.Clean(dockerfile))
	dockerfileDir := guestContextDir
	if dir := filepath.ToSlash(filepath.Dir(cleanDockerfile)); dir != "." && dir != "/" {
		dockerfileDir = guestContextDir + "/" + strings.TrimPrefix(dir, "/")
	}

	arguments := []string{
		"--addr", buildkitSocketInVM,
		"build", "--progress", "plain",
		"--frontend", "dockerfile.v0",
		"--local", "context=" + guestContextDir,
		"--local", "dockerfile=" + dockerfileDir,
		"--opt", "filename=" + filepath.Base(cleanDockerfile),
	}
	if spec.NoCache {
		arguments = append(arguments, "--no-cache")
	}
	names := make([]string, 0, len(spec.Args))
	var argValues []string
	for name := range spec.Args {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		arguments = append(arguments, "--opt", "build-arg:"+name+"="+spec.Args[name])
		argValues = append(argValues, spec.Args[name])
	}
	contexts, err := driver.builderNamedImageContexts(argValues)
	if err != nil {
		return nil, err
	}
	arguments = append(arguments, contexts...)
	arguments = append(arguments,
		"--output", "type=oci,tar=false,compression=uncompressed,dest="+guestLayoutDest+",name="+spec.Tag)
	return arguments, nil
}

func (driver *Driver) builderNamedImageContexts(values []string) ([]string, error) {
	var arguments []string
	seen := map[string]bool{}
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		present, err := driver.ImageExists(context.Background(), value)
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		digest, err := ocilayout.LayoutDigest(driver.layoutPath(value))
		if err != nil {
			return nil, err
		}
		alias := fmt.Sprintf("image%d", len(seen))
		guestLayout := guestImagesMount + "/" + ocilayout.EscapeTag(value) + "/" + ocilayout.LayoutDirectory
		arguments = append(arguments,
			"--oci-layout", alias+"="+guestLayout,
			"--opt", "context:"+value+"=oci-layout://"+alias+"@"+digest)
	}
	return arguments, nil
}

func buildExt4PackScript(jobID, guestLayout, guestDiskOut string) string {
	work := "/var/lib/buildkit/pack-" + jobID
	return fmt.Sprintf(`set -eu
work=%q
cleanup() { rm -rf "$work"; }
trap cleanup EXIT
mkdir -p "$work"
%s pack-rootfs %q "$work" %q
`, work, guestInitPath, guestLayout, guestDiskOut)
}

// ReleaseBuilder stops the ephemeral BuildKit builder microVM so it holds no
// guest memory between image builds.
func (driver *Driver) ReleaseBuilder(ctx context.Context) error {
	if driver.stateDirectory == "" {
		return nil
	}
	unlock, err := driver.lockBuilder()
	if err != nil {
		return err
	}
	defer unlock()

	vsockPath, _ := driver.builderSocketPath()
	return driver.stopDirectoryVM(ctx, "image builder", driver.builderDirectory(), vsockPath)
}

// DeleteBuilder stops the BuildKit builder microVM, removes its persistent
// cache disk, and prunes any superseded cached assets.
func (driver *Driver) DeleteBuilder(ctx context.Context) (bool, error) {
	if err := driver.requireStateDirectory(); err != nil {
		return false, err
	}
	prunedAssets := driver.pruneStaleAssets()
	builderDir := driver.builderDirectory()
	if !driver.fileExists(filepath.Join(builderDir, builderCacheDisk)) &&
		driver.processForDirectory(builderDir) == 0 {
		return prunedAssets, nil
	}
	unlock, err := driver.lockBuilder()
	if err != nil {
		return false, err
	}
	vsockPath, _ := driver.builderSocketPath()
	stopErr := driver.stopDirectoryVM(ctx, "image builder", builderDir, vsockPath)
	unlock()
	if stopErr != nil {
		return false, stopErr
	}
	if err := os.RemoveAll(builderDir); err != nil {
		return false, fmt.Errorf("cannot delete image builder state: %w", err)
	}
	return true, nil
}

func (driver *Driver) pruneStaleAssets() bool {
	keep := map[string]bool{"downloads": true}
	if PinnedKernelSHA256 != "" {
		short := strings.ToLower(PinnedKernelSHA256)
		if len(short) > 12 {
			short = short[:12]
		}
		keep["kernel-"+short] = true
	} else if driver.kernelFS != nil {
		if compressed, err := fs.ReadFile(driver.kernelFS, kernelArchiveAsset); err == nil && len(compressed) > 0 {
			sum := sha256.Sum256(compressed)
			keep["kernel-"+hex.EncodeToString(sum[:])[:12]] = true
		}
	}
	if guestBinary, err := driver.readEmbeddedGuestBinary(); err == nil {
		keyHash := sha256.New()
		keyHash.Write([]byte(alpineMinirootfsSHA256 + "\n" + buildkitVersion + "\n" + prisonBuilderScript + "\n"))
		keyHash.Write(guestBinary)
		keep["builder-"+hex.EncodeToString(keyHash.Sum(nil))[:12]] = true
	}
	if len(keep) == 1 {
		return false
	}
	unlock, err := driver.lockAssets()
	if err != nil {
		return false
	}
	defer unlock()

	entries, err := os.ReadDir(driver.assetsDirectory())
	if err != nil {
		return false
	}
	removed := false
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || keep[name] {
			continue
		}
		if strings.HasPrefix(name, "builder-") && keepHasPrefix(keep, "builder-") {
			if os.RemoveAll(filepath.Join(driver.assetsDirectory(), name)) == nil {
				removed = true
			}
		} else if strings.HasPrefix(name, "kernel-") && keepHasPrefix(keep, "kernel-") {
			if os.RemoveAll(filepath.Join(driver.assetsDirectory(), name)) == nil {
				removed = true
			}
		}
	}
	return removed
}

func keepHasPrefix(keep map[string]bool, prefix string) bool {
	for k := range keep {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}
