package vz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"prison/internal/flock"
	"prison/internal/fstree"
	"prison/internal/isolator"
	"prison/internal/isolator/machineclient"
	"prison/internal/isolator/vmstore"
	"prison/internal/machine"
	"prison/internal/ocilayout"
)

const (
	defaultDockerfile        = "Dockerfile"
	builderCommandPath       = "/usr/local/bin/prison-builder"
	builderCacheDisk         = "cache.ext4"
	locksDirectory           = ".locks"
	builderLockFile          = "builder.lock"
	builderLeaseFile         = "builder.lease"
	builderLeasePollInterval = 15 * time.Millisecond
	builderCacheBytes        = 32 << 30 // 32 GiB sparse ext4 cache disk
	builderCPUs              = 4
	builderMemoryMiB         = 2048
	guestImagesMount         = "/mnt/images"
	guestStagingMount        = "/mnt/staging"
	buildkitSocketInVM       = "unix:///run/buildkit/buildkitd.sock"
	buildkitReadyTimeout     = 60 * time.Second
	builderInitrdBootCmdLine = "console=hvc0 rdinit=" + machine.GuestBinary + " reboot=k panic=1 rw -- init --machine"
)

func (driver *Driver) imagesDirectory() string {
	return filepath.Join(driver.stateDirectory, "images")
}

func (driver *Driver) imageStore() ocilayout.Store {
	return ocilayout.Store{Root: driver.imagesDirectory()}
}

func (driver *Driver) imageDirectory(tag string) string {
	return driver.imageStore().ImageDir(tag)
}

func (driver *Driver) layoutPath(tag string) string {
	return driver.imageStore().LayoutPath(tag)
}

func (driver *Driver) diskPath(tag string) string {
	return driver.imageStore().DiskPath(tag, boxDiskFile)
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

func (driver *Driver) locksDirectory() string {
	return filepath.Join(driver.stateDirectory, locksDirectory)
}

func (driver *Driver) lockBuilder() (func(), error) {
	dir := driver.locksDirectory()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", dir, err)
	}
	return flock.Lock(filepath.Join(dir, builderLockFile))
}

func (driver *Driver) builderLeasePath() string {
	return filepath.Join(driver.locksDirectory(), builderLeaseFile)
}

// acquireBuilderLease acquires a shared flock on the builder lease file across
// goroutines and processes so `ReleaseBuilder` and `DeleteBuilder` wait for
// active jobs to finish.
func (driver *Driver) acquireBuilderLease() (func(), error) {
	dir := driver.locksDirectory()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", dir, err)
	}
	return flock.LockShared(driver.builderLeasePath())
}

// waitForBuilderLeases waits until every shared builder lease closes, then
// acquires an exclusive lease while the caller stops the builder VM.
func (driver *Driver) waitForBuilderLeases(ctx context.Context) (func(), error) {
	dir := driver.locksDirectory()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", dir, err)
	}
	return flock.LockExclusiveContext(ctx, driver.builderLeasePath(), builderLeasePollInterval)
}

func (driver *Driver) acquireBuilder(ctx context.Context) (string, bool, func(), error) {
	unlock, err := driver.lockBuilder()
	if err != nil {
		return "", false, nil, err
	}
	defer unlock()

	vsockPath, started, err := driver.ensureBuilderRunningLocked(ctx)
	if err != nil {
		return "", false, nil, err
	}
	releaseLease, err := driver.acquireBuilderLease()
	if err != nil {
		return "", false, nil, err
	}
	return vsockPath, started, releaseLease, nil
}

func (driver *Driver) ensureBuilderRunningLocked(ctx context.Context) (string, bool, error) {
	vsockPath, err := driver.builderSocketPath()
	if err != nil {
		return "", false, err
	}
	builderDir := driver.builderDirectory()
	for _, dir := range []string{driver.imagesDirectory(), driver.builderStagingDirectory()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", false, fmt.Errorf("cannot create %s: %w", dir, err)
		}
	}

	if driver.processForDirectory(builderDir) != 0 {
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := machineclient.Ask(pingCtx, vsockPath, machine.OperationPing)
		cancel()
		if err == nil {
			return vsockPath, false, nil
		}
		_ = driver.stopDirectoryVM(ctx, "image builder", builderDir, vsockPath)
	}

	helper, err := driver.helperPath()
	if err != nil {
		return "", false, err
	}
	kernel, err := driver.ensureKernelPath(ctx)
	if err != nil {
		return "", false, err
	}
	initrd, err := driver.ensureBuilderInitrdPath(ctx)
	if err != nil {
		return "", false, err
	}

	cachePath := filepath.Join(builderDir, builderCacheDisk)
	if !driver.fileExists(cachePath) {
		cacheFile, err := os.OpenFile(cachePath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return "", false, fmt.Errorf("cannot create builder cache disk: %w", err)
		}
		if err := cacheFile.Truncate(builderCacheBytes); err != nil {
			cacheFile.Close()
			os.Remove(cachePath)
			return "", false, fmt.Errorf("cannot size builder cache disk: %w", err)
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
		return "", false, err
	}
	configDiskPath := filepath.Join(builderDir, configDiskFile)
	if err := os.WriteFile(configDiskPath, configDisk, 0o600); err != nil {
		return "", false, fmt.Errorf("cannot write builder config disk: %w", err)
	}

	logPath := filepath.Join(builderDir, consoleLogFile)
	os.Remove(vsockPath)

	padDiskPath := filepath.Join(builderDir, "pad.disk")
	if err := os.WriteFile(padDiskPath, make([]byte, 4096), 0o600); err != nil {
		return "", false, fmt.Errorf("cannot write builder pad disk: %w", err)
	}

	// Attach `pad.disk` at /dev/vda, `config.disk` at /dev/vdb
	// (`machine.ConfigDevice`), and `cache.ext4` at /dev/vdc while booting from
	// initramfs.
	vmDoc := vzConfigDocument{
		CPUs:        builderCPUs,
		MemoryMiB:   builderMemoryMiB,
		KernelPath:  kernel,
		InitrdPath:  initrd,
		CommandLine: builderInitrdBootCmdLine,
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
	}
	vmBytes, _ := json.MarshalIndent(vmDoc, "", "  ")
	vmConfigPath := filepath.Join(builderDir, vmConfigFile)
	if err := os.WriteFile(vmConfigPath, vmBytes, 0o600); err != nil {
		return "", false, err
	}

	consoleFile, err := openConsoleLog(logPath)
	if err != nil {
		return "", false, err
	}
	defer consoleFile.Close()

	exited, terminate, err := spawnDetachedVM(helper, vmConfigPath, filepath.Join(builderDir, processFile), consoleFile)
	if err != nil {
		return "", false, err
	}
	if err := driver.waitForAgent(ctx, "image builder", vsockPath, exited,
		func() string { return vmstore.ReadLogTail(logPath, logTailLines) }); err != nil {
		terminate()
		_ = os.Remove(vsockPath)
		return "", false, err
	}
	if err := driver.waitForBuildKitDaemon(ctx, vsockPath, logPath); err != nil {
		terminate()
		_ = os.Remove(vsockPath)
		return "", false, err
	}
	return vsockPath, true, nil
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
				vmstore.ReadLogTail(logPath, logTailLines))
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
	contextFS := spec.ContextFS
	if contextFS == nil {
		if spec.Context == "" {
			return fmt.Errorf("build context for %s is empty", spec.Tag)
		}
		contextFS = os.DirFS(spec.Context)
	}

	unlockImage, err := driver.imageStore().LockImage(spec.Tag)
	if err != nil {
		return err
	}
	defer unlockImage()

	vsockPath, _, releaseLease, err := driver.acquireBuilder(ctx)
	if err != nil {
		return err
	}
	defer releaseLease()

	stagingDir := driver.builderStagingDirectory()
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", stagingDir, err)
	}
	hostJobDir, err := os.MkdirTemp(stagingDir, "job-*")
	if err != nil {
		return fmt.Errorf("cannot create staging directory for %s: %w",
			spec.Tag, err)
	}
	defer os.RemoveAll(hostJobDir)
	jobID := filepath.Base(hostJobDir)
	hostContextDir := filepath.Join(hostJobDir, "context")
	if err := fstree.ExtractFS(contextFS, hostContextDir); err != nil {
		return fmt.Errorf("cannot stage build context for %s: %w", spec.Tag, err)
	}

	escaped := ocilayout.EscapeTag(spec.Tag)
	hostImageDir := driver.imageDirectory(spec.Tag)
	if err := os.MkdirAll(hostImageDir, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", hostImageDir, err)
	}
	workDir, err := os.MkdirTemp(hostImageDir, "build-*")
	if err != nil {
		return fmt.Errorf("cannot create output directory for %s: %w",
			spec.Tag, err)
	}
	defer os.RemoveAll(workDir)
	hostLayoutPartial := filepath.Join(workDir, ocilayout.LayoutDirectory)

	guestContextDir := guestStagingMount + "/" + jobID + "/context"
	guestLayoutPartial := guestImagesMount + "/" + escaped + "/" +
		filepath.Base(workDir) + "/" + ocilayout.LayoutDirectory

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
		if err != nil {
			return fmt.Errorf("cannot build image %s: %w", spec.Tag, err)
		}
		return fmt.Errorf("cannot build image %s", spec.Tag)
	}

	if _, err := ocilayout.LayoutDigest(hostLayoutPartial); err != nil {
		return err
	}
	// Pack `rootfs.ext4` lazily in `ensureDisk` so intermediate layers and
	// unused `prison/base:*` images never store a redundant unpacked ext4 disk.
	return driver.imageStore().CommitLayoutLocked(spec.Tag, hostLayoutPartial, boxDiskFile)
}

// ComposeImage builds `tag` by stacking `baseTag` with each independent
// `inmateTags` delta layer in pure Go (hardlinking OCI blobs with zero copy).
func (driver *Driver) ComposeImage(
	ctx context.Context, tag, baseTag string, inmateTags []string,
) error {
	if err := driver.requireStateDirectory(); err != nil {
		return err
	}
	return driver.imageStore().Compose(tag, baseTag, inmateTags, boxDiskFile)
}

// ensureDisk lazily packs `rootfs.ext4` on first box creation for `tag`,
// matching `aws-firecracker` so intermediate layers never allocate disk images.
func (driver *Driver) ensureDisk(ctx context.Context, tag string, output io.Writer) (string, error) {
	disk := driver.diskPath(tag)
	if _, err := os.Stat(disk); err == nil {
		return disk, nil
	}

	startedHere := false
	defer func() {
		if startedHere {
			_ = driver.ReleaseBuilder(context.WithoutCancel(ctx))
		}
	}()

	unlockImage, err := driver.imageStore().LockImage(tag)
	if err != nil {
		return "", err
	}
	defer unlockImage()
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

	vsockPath, started, releaseLease, err := driver.acquireBuilder(ctx)
	if err != nil {
		return "", err
	}
	startedHere = started
	defer releaseLease()

	escaped := ocilayout.EscapeTag(tag)
	workDir, err := os.MkdirTemp(driver.imageDirectory(tag), "pack-*")
	if err != nil {
		return "", fmt.Errorf("cannot create pack directory for %s: %w", tag, err)
	}
	defer os.RemoveAll(workDir)
	hostDiskPartial := filepath.Join(workDir, boxDiskFile)

	guestLayout := guestImagesMount + "/" + escaped + "/" + ocilayout.LayoutDirectory
	guestDiskPartial := guestImagesMount + "/" + escaped + "/" +
		filepath.Base(workDir) + "/" + boxDiskFile
	packScript := buildExt4PackScript(guestLayout, guestDiskPartial)

	if output == nil {
		output = os.Stderr
	}
	packStatus, err := machineclient.Exec(ctx, vsockPath, isolator.ExecSpec{
		Box:     "prison-builder",
		Command: []string{"/bin/sh", "-c", packScript},
		UID:     0,
		GID:     0,
		Stdout:  output,
		Stderr:  output,
	})
	if err != nil || packStatus != 0 {
		if err != nil {
			return "", fmt.Errorf("cannot pack rootfs disk for %s: %w", tag, err)
		}
		return "", fmt.Errorf("cannot pack rootfs disk for %s", tag)
	}
	if err := os.Rename(hostDiskPartial, disk); err != nil {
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
	return driver.imageStore().NamedImageContexts(values, func(tag string) string {
		return guestImagesMount + "/" + ocilayout.EscapeTag(tag) + "/" + ocilayout.LayoutDirectory
	})
}

func buildExt4PackScript(guestLayout, guestDiskOut string) string {
	return fmt.Sprintf(`set -eu
mkdir -p /var/lib/buildkit
work=$(mktemp -d /var/lib/buildkit/pack-XXXXXX)
cleanup() { rm -rf "$work"; }
trap cleanup EXIT
%s pack-rootfs %q "$work" %q
`, machine.GuestBinary, guestLayout, guestDiskOut)
}

// ReleaseBuilder waits for active builder jobs to finish and stops the
// ephemeral BuildKit builder microVM so it uses no guest memory between image
// builds.
func (driver *Driver) ReleaseBuilder(ctx context.Context) error {
	if driver.stateDirectory == "" {
		return nil
	}
	unlock, err := driver.lockBuilder()
	if err != nil {
		return err
	}
	defer unlock()

	releaseLeases, err := driver.waitForBuilderLeases(ctx)
	if err != nil {
		return err
	}
	defer releaseLeases()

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
	defer unlock()

	releaseLeases, err := driver.waitForBuilderLeases(ctx)
	if err != nil {
		return false, err
	}
	defer releaseLeases()

	vsockPath, _ := driver.builderSocketPath()
	if err := driver.stopDirectoryVM(ctx, "image builder", builderDir, vsockPath); err != nil {
		return false, err
	}
	if err := os.RemoveAll(builderDir); err != nil {
		return false, fmt.Errorf("cannot delete image builder state: %w", err)
	}
	return true, nil
}

func (driver *Driver) pruneStaleAssets() bool {
	keep := map[string]bool{"downloads": true}
	if driver.pinnedKernelSHA256 != "" {
		short := strings.ToLower(driver.pinnedKernelSHA256)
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
		keep["builder-"+builderInitrdKey(guestBinary)] = true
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
