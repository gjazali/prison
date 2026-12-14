package vz

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"prison/internal/ui"
)

const (
	kernelAssetEnv     = "PRISON_VZ_KERNEL"
	builderInitrdEnv   = "PRISON_VZ_BUILDER_INITRD"
	assetsBaseURLEnv   = "PRISON_VZ_ASSETS_BASE_URL"
	defaultReleasesURL = "https://github.com/gjazali/prison/releases"

	kernelArchiveAsset   = "linux-arm64.gz"
	embeddedGuestRelPath = "images/base/prison-guest"

	alpineVersion          = "3.22.2"
	alpineMinirootfsName   = "alpine-minirootfs-3.22.2-aarch64.tar.gz"
	alpineMinirootfsURL    = "https://dl-cdn.alpinelinux.org/alpine/v3.22/releases/aarch64/" + alpineMinirootfsName
	alpineMinirootfsSHA256 = "6bf491907b705caa5fc65773fbbc1d0954530b6c455d4446f670a4c1fdcea489"

	buildkitVersion       = "v0.33.1"
	buildkitArchiveName   = "buildkit-" + buildkitVersion + ".linux-arm64.tar.gz"
	buildkitDownloadURL   = "https://github.com/moby/buildkit/releases/download/" + buildkitVersion + "/" + buildkitArchiveName
	buildkitReleaseAPIURL = "https://api.github.com/repos/moby/buildkit/releases/tags/" + buildkitVersion
)

const prisonBuilderScript = `#!/bin/sh
set -eu
export PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

ip link set eth0 up
udhcpc -i eth0 -n -q -t 15 -T 2

mkdir -p /var/lib/buildkit /run/buildkit /var/cache/apk
pkgs="ca-certificates e2fsprogs fuse-overlayfs iproute2 iptables runc"
if [ -b /dev/vdc ] && mount -t ext4 -o noatime /dev/vdc /var/lib/buildkit 2>/dev/null; then
  mkdir -p /var/lib/buildkit/apk-cache
  apk --cache-dir /var/lib/buildkit/apk-cache --no-network add $pkgs >/dev/null 2>&1 \
    || apk --cache-dir /var/lib/buildkit/apk-cache add $pkgs >/dev/null
else
  apk --cache-dir /var/cache/apk add $pkgs >/dev/null
  if [ -b /dev/vdc ]; then
    mkfs.ext4 -q -F /dev/vdc
    mount -t ext4 -o noatime /dev/vdc /var/lib/buildkit
    mkdir -p /var/lib/buildkit/apk-cache
    cp -a /var/cache/apk/. /var/lib/buildkit/apk-cache/ 2>/dev/null || true
  fi
fi

exec buildkitd \
  --addr unix:///run/buildkit/buildkitd.sock \
  --root /var/lib/buildkit \
  --oci-worker=true \
  --containerd-worker=false
`

func (driver *Driver) assetsDirectory() string {
	return filepath.Join(driver.stateDirectory, "assets")
}

func (driver *Driver) downloadsDirectory() string {
	return filepath.Join(driver.assetsDirectory(), "downloads")
}

func (driver *Driver) lockAssets() (func(), error) {
	dir := driver.assetsDirectory()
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

// ensureKernelPath resolves the arm64 Linux guest kernel in order:
//  1. `PRISON_VZ_KERNEL` override (raw `Image` or `.gz` archive)
//  2. Embedded `images/kernel/linux-arm64.gz` in `prison.KernelAssets`
//  3. Pinned or `.sha256`-verified GitHub Release `linux-arm64.gz`
func (driver *Driver) ensureKernelPath(ctx context.Context) (string, error) {
	if err := driver.requireStateDirectory(); err != nil {
		return "", err
	}
	if override := strings.TrimSpace(driver.getenv(kernelAssetEnv)); override != "" {
		return driver.resolveLocalKernel(override)
	}

	unlock, err := driver.lockAssets()
	if err != nil {
		return "", err
	}
	defer unlock()

	if embedded, ok, embErr := driver.unpackEmbeddedKernel(); embErr != nil {
		return "", embErr
	} else if ok {
		return embedded, nil
	}

	if PinnedKernelSHA256 != "" {
		cached := driver.cachedKernelPath(PinnedKernelSHA256)
		if driver.fileExists(cached) {
			return cached, nil
		}
	}

	baseURL := driver.assetDownloadBaseURL()
	expectedSHA := strings.ToLower(strings.TrimSpace(PinnedKernelSHA256))
	if expectedSHA == "" {
		fetchedSHA, fetchErr := driver.fetchRemoteSHA256(ctx, baseURL+"/"+kernelArchiveAsset+".sha256")
		if fetchErr != nil {
			return "", fmt.Errorf(
				"no embedded guest kernel in this build (run `make kernel && make` to build and embed it, or set %s): remote lookup at %s failed: %w",
				kernelAssetEnv, baseURL, fetchErr)
		}
		expectedSHA = fetchedSHA
	}

	cached := driver.cachedKernelPath(expectedSHA)
	if driver.fileExists(cached) {
		return cached, nil
	}
	ui.Progress("downloading guest kernel (%s)", kernelArchiveAsset)
	if err := driver.downloadAndUnpackGzip(ctx, baseURL+"/"+kernelArchiveAsset, expectedSHA, cached); err != nil {
		return "", fmt.Errorf("cannot install guest kernel: %w", err)
	}
	return cached, nil
}

func (driver *Driver) unpackEmbeddedKernel() (string, bool, error) {
	if driver.kernelFS == nil {
		return "", false, nil
	}
	compressed, err := fs.ReadFile(driver.kernelFS, kernelArchiveAsset)
	if errors.Is(err, fs.ErrNotExist) || len(compressed) == 0 {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("cannot read embedded kernel: %w", err)
	}
	sum := sha256.Sum256(compressed)
	digest := hex.EncodeToString(sum[:])
	target := driver.cachedKernelPath(digest)
	if !driver.fileExists(target) {
		if err := unpackGzipReader(bytes.NewReader(compressed), target); err != nil {
			return "", false, fmt.Errorf("cannot unpack embedded kernel: %w", err)
		}
	}
	if err := verifyKernelVirtioFS(target); err != nil {
		os.Remove(target)
		return "", false, fmt.Errorf("%w (rebuild the kernel with `make kernel && make`)", err)
	}
	return target, true, nil
}

// verifyKernelVirtioFS inspects embedded IKCONFIG (when present) so an older
// Firecracker-only `linux-arm64.gz` missing `CONFIG_VIRTIO_FS=y` fails early
// with a clear rebuild hint instead of failing inside guest mount init.
func verifyKernelVirtioFS(kernelImagePath string) error {
	raw, err := os.ReadFile(kernelImagePath)
	if err != nil {
		return err
	}
	start := bytes.Index(raw, []byte("IKCFG_ST"))
	if start < 0 {
		return nil
	}
	rest := raw[start+len("IKCFG_ST"):]
	end := bytes.Index(rest, []byte("IKCFG_ED"))
	if end <= 0 {
		return nil
	}
	gz, err := gzip.NewReader(bytes.NewReader(rest[:end]))
	if err != nil {
		return nil
	}
	defer gz.Close()
	cfgBytes, err := io.ReadAll(gz)
	if err != nil {
		return nil
	}
	if !bytes.Contains(cfgBytes, []byte("CONFIG_VIRTIO_FS=y")) {
		return errors.New("guest kernel does not have CONFIG_VIRTIO_FS=y enabled")
	}
	return nil
}

func (driver *Driver) cachedKernelPath(digestHex string) string {
	short := digestHex
	if len(short) > 12 {
		short = short[:12]
	}
	return filepath.Join(driver.assetsDirectory(), "kernel-"+short, "Image")
}

func (driver *Driver) resolveLocalKernel(localPath string) (string, error) {
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return "", fmt.Errorf("%s=%q is not valid: %w", kernelAssetEnv, localPath, err)
	}
	info, err := os.Stat(absPath)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s=%q does not name a regular file", kernelAssetEnv, localPath)
	}
	if !strings.HasSuffix(absPath, ".gz") {
		if err := verifyKernelVirtioFS(absPath); err != nil {
			return "", fmt.Errorf("%s=%s: %w", kernelAssetEnv, absPath, err)
		}
		return absPath, nil
	}
	unlock, err := driver.lockAssets()
	if err != nil {
		return "", err
	}
	defer unlock()

	digest, err := sha256OfFile(absPath)
	if err != nil {
		return "", err
	}
	cached := driver.cachedKernelPath(digest)
	if !driver.fileExists(cached) {
		f, openErr := os.Open(absPath)
		if openErr != nil {
			return "", openErr
		}
		defer f.Close()
		if err := unpackGzipReader(f, cached); err != nil {
			return "", fmt.Errorf("cannot unpack %s: %w", absPath, err)
		}
	}
	if err := verifyKernelVirtioFS(cached); err != nil {
		os.Remove(cached)
		return "", fmt.Errorf("%s=%s: %w", kernelAssetEnv, absPath, err)
	}
	return cached, nil
}

// ensureBuilderInitrdPath assembles and caches a compressed Linux initramfs
// (`initramfs.cpio.gz`) in pure Go from official SHA-256-verified Alpine
// minirootfs + Moby BuildKit releases and the embedded `prison-guest` binary.
func (driver *Driver) ensureBuilderInitrdPath(ctx context.Context) (string, error) {
	if err := driver.requireStateDirectory(); err != nil {
		return "", err
	}
	if override := strings.TrimSpace(driver.getenv(builderInitrdEnv)); override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", fmt.Errorf("%s=%q is not valid: %w", builderInitrdEnv, override, err)
		}
		if info, statErr := os.Stat(abs); statErr != nil || !info.Mode().IsRegular() {
			return "", fmt.Errorf("%s=%q does not name a regular file", builderInitrdEnv, override)
		}
		return abs, nil
	}

	guestBinary, err := driver.readEmbeddedGuestBinary()
	if err != nil {
		return "", err
	}
	keyHash := sha256.New()
	keyHash.Write([]byte(alpineMinirootfsSHA256 + "\n" + buildkitVersion + "\n" + prisonBuilderScript + "\n"))
	keyHash.Write(guestBinary)
	builderKey := hex.EncodeToString(keyHash.Sum(nil))[:12]

	unlock, err := driver.lockAssets()
	if err != nil {
		return "", err
	}
	defer unlock()

	target := filepath.Join(driver.assetsDirectory(), "builder-"+builderKey, "initramfs.cpio.gz")
	if driver.fileExists(target) {
		return target, nil
	}

	alpineTar, err := driver.ensureCachedDownload(
		ctx, "Alpine minirootfs "+alpineVersion, alpineMinirootfsURL,
		alpineMinirootfsName, alpineMinirootfsSHA256)
	if err != nil {
		return "", err
	}
	bkSHA, err := driver.resolveBuildKitSHA256(ctx)
	if err != nil {
		return "", err
	}
	buildkitTar, err := driver.ensureCachedDownload(
		ctx, "BuildKit "+buildkitVersion, buildkitDownloadURL,
		buildkitArchiveName, bkSHA)
	if err != nil {
		return "", err
	}

	ui.Progress("assembling image builder initramfs")
	if err := assembleBuilderInitramfs(alpineTar, buildkitTar, guestBinary, target); err != nil {
		return "", fmt.Errorf("cannot assemble image builder initramfs: %w", err)
	}
	return target, nil
}

func (driver *Driver) readEmbeddedGuestBinary() ([]byte, error) {
	if driver.guestAssets == nil {
		return nil, errors.New("this build has no embedded prison-guest binary. Run `make build`")
	}
	data, err := fs.ReadFile(driver.guestAssets, embeddedGuestRelPath)
	if err != nil || len(data) == 0 {
		return nil, fmt.Errorf("the embedded guest binary (%s) is missing. Run `make build`",
			embeddedGuestRelPath)
	}
	return data, nil
}

func (driver *Driver) ensureCachedDownload(
	ctx context.Context, label, url, filename, expectedSHA string,
) (string, error) {
	dir := driver.downloadsDirectory()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	target := filepath.Join(dir, filename)
	if driver.fileExists(target) {
		if got, err := sha256OfFile(target); err == nil && strings.EqualFold(got, expectedSHA) {
			return target, nil
		}
		_ = os.Remove(target)
	}

	ui.Progress("downloading %s", label)
	tmp, err := os.CreateTemp(dir, ".dl-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		tmp.Close()
		return "", err
	}
	resp, err := driver.httpClient.Do(req)
	if err != nil {
		tmp.Close()
		return "", fmt.Errorf("cannot download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		tmp.Close()
		return "", fmt.Errorf("%s returned HTTP %d", url, resp.StatusCode)
	}

	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, hasher), resp.Body); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(gotSHA, expectedSHA) {
		return "", fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s",
			url, gotSHA, expectedSHA)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return "", err
	}
	return target, nil
}

func (driver *Driver) resolveBuildKitSHA256(ctx context.Context) (string, error) {
	dir := driver.downloadsDirectory()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	cachedSumFile := filepath.Join(dir, buildkitArchiveName+".sha256")
	if raw, err := os.ReadFile(cachedSumFile); err == nil {
		if sum := strings.ToLower(strings.TrimSpace(string(raw))); len(sum) == sha256.Size*2 {
			if _, decErr := hex.DecodeString(sum); decErr == nil {
				return sum, nil
			}
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildkitReleaseAPIURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := driver.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("cannot query BuildKit %s release metadata: %w", buildkitVersion, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("BuildKit %s release metadata returned HTTP %d", buildkitVersion, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}
	var release struct {
		Assets []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &release); err != nil {
		return "", fmt.Errorf("cannot parse BuildKit release metadata: %w", err)
	}
	for _, asset := range release.Assets {
		if asset.Name != buildkitArchiveName {
			continue
		}
		sum := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(asset.Digest), "sha256:"))
		if len(sum) == sha256.Size*2 {
			if _, decErr := hex.DecodeString(sum); decErr == nil {
				_ = os.WriteFile(cachedSumFile, []byte(sum+"\n"), 0o600)
				return sum, nil
			}
		}
	}
	return "", fmt.Errorf("BuildKit release %s has no SHA-256 digest for %s",
		buildkitVersion, buildkitArchiveName)
}

func assembleBuilderInitramfs(
	alpineTarPath, buildkitTarPath string, guestBinary []byte, target string,
) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".initrd-*.cpio.gz")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	gz := gzip.NewWriter(tmp)
	cpioOut := newCPIOWriter(gz)

	alpineFile, err := os.Open(alpineTarPath)
	if err != nil {
		tmp.Close()
		return err
	}
	err = copyTarGzIntoCPIO(alpineFile, cpioOut, nil)
	alpineFile.Close()
	if err != nil {
		tmp.Close()
		return fmt.Errorf("unpacking alpine minirootfs: %w", err)
	}

	bkFile, err := os.Open(buildkitTarPath)
	if err != nil {
		tmp.Close()
		return err
	}
	err = copyTarGzIntoCPIO(bkFile, cpioOut, func(entryPath string) (string, bool) {
		switch entryPath {
		case "bin/buildkitd", "bin/buildctl":
			return path.Join("usr/local/bin", path.Base(entryPath)), true
		default:
			return "", false
		}
	})
	bkFile.Close()
	if err != nil {
		tmp.Close()
		return fmt.Errorf("unpacking buildkit binaries: %w", err)
	}

	if err := cpioOut.WriteFile("usr/local/bin/prison-guest", 0o755, guestBinary); err != nil {
		tmp.Close()
		return err
	}
	if err := cpioOut.WriteSymlink("init", "/usr/local/bin/prison-guest"); err != nil {
		tmp.Close()
		return err
	}
	if err := cpioOut.WriteFile("usr/local/bin/prison-builder", 0o755, []byte(prisonBuilderScript)); err != nil {
		tmp.Close()
		return err
	}
	if err := cpioOut.Close(); err != nil {
		tmp.Close()
		return err
	}
	if err := gz.Close(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, target)
}

func (driver *Driver) assetDownloadBaseURL() string {
	if override := strings.TrimRight(strings.TrimSpace(driver.getenv(assetsBaseURLEnv)), "/"); override != "" {
		return override
	}
	tag := strings.TrimSpace(ReleaseTag)
	if tag == "" && strings.HasPrefix(driver.version, "v") && !strings.Contains(driver.version, "-dev") {
		tag = driver.version
	}
	if tag != "" {
		return defaultReleasesURL + "/download/" + tag
	}
	return defaultReleasesURL + "/latest/download"
}

func (driver *Driver) fetchRemoteSHA256(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := driver.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return "", errors.New("empty sha256 file")
	}
	sum := strings.ToLower(fields[0])
	if len(sum) != sha256.Size*2 {
		return "", fmt.Errorf("invalid sha256 digest %q", sum)
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return "", fmt.Errorf("invalid sha256 digest %q", sum)
	}
	return sum, nil
}

func (driver *Driver) downloadAndUnpackGzip(
	ctx context.Context, url, expectedSHA, target string,
) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	archiveTmp, err := os.CreateTemp(filepath.Dir(target), ".download-*.gz")
	if err != nil {
		return err
	}
	archivePath := archiveTmp.Name()
	defer os.Remove(archivePath)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		archiveTmp.Close()
		return err
	}
	resp, err := driver.httpClient.Do(req)
	if err != nil {
		archiveTmp.Close()
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		archiveTmp.Close()
		return fmt.Errorf("%s returned HTTP %d", url, resp.StatusCode)
	}

	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(archiveTmp, hasher), resp.Body); err != nil {
		archiveTmp.Close()
		return err
	}
	if err := archiveTmp.Close(); err != nil {
		return err
	}
	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(gotSHA, expectedSHA) {
		return fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s",
			url, gotSHA, expectedSHA)
	}

	archiveFile, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer archiveFile.Close()
	return unpackGzipReader(archiveFile, target)
}

func unpackGzipReader(r io.Reader, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()

	tmp, err := os.CreateTemp(filepath.Dir(target), ".unpack-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := io.Copy(tmp, gz); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, target)
}

func sha256OfFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}
