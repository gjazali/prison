package vz

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"prison/internal/ui"
)

const (
	kernelAssetEnv     = "PRISON_VZ_KERNEL"
	builderAssetEnv    = "PRISON_VZ_BUILDER_ROOTFS"
	assetsBaseURLEnv   = "PRISON_VZ_ASSETS_BASE_URL"
	defaultReleasesURL = "https://github.com/gjazali/prison/releases"

	kernelArchiveAsset  = "linux-arm64.gz"
	builderArchiveAsset = "builder-arm64.ext4.gz"
)

type assetSpec struct {
	label        string
	envVar       string
	archiveName  string
	unpackedName string
	pinnedSHA256 string
}

func (driver *Driver) kernelAssetSpec() assetSpec {
	return assetSpec{
		label:        "guest kernel",
		envVar:       kernelAssetEnv,
		archiveName:  kernelArchiveAsset,
		unpackedName: "Image",
		pinnedSHA256: PinnedKernelSHA256,
	}
}

func (driver *Driver) builderAssetSpec() assetSpec {
	return assetSpec{
		label:        "image builder rootfs",
		envVar:       builderAssetEnv,
		archiveName:  builderArchiveAsset,
		unpackedName: "builder-rootfs.ext4",
		pinnedSHA256: PinnedBuilderSHA256,
	}
}

func (driver *Driver) assetsDirectory() string {
	return filepath.Join(driver.stateDirectory, "assets")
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

func (driver *Driver) ensureKernelPath(ctx context.Context) (string, error) {
	return driver.ensureAsset(ctx, driver.kernelAssetSpec())
}

func (driver *Driver) ensureBuilderRootfsPath(ctx context.Context) (string, error) {
	return driver.ensureAsset(ctx, driver.builderAssetSpec())
}

func (driver *Driver) ensureAsset(ctx context.Context, spec assetSpec) (string, error) {
	if err := driver.requireStateDirectory(); err != nil {
		return "", err
	}
	if override := strings.TrimSpace(driver.getenv(spec.envVar)); override != "" {
		return driver.resolveLocalAsset(override, spec)
	}
	unlock, err := driver.lockAssets()
	if err != nil {
		return "", err
	}
	defer unlock()

	if spec.pinnedSHA256 != "" {
		cached := driver.cachedAssetPath(spec, spec.pinnedSHA256)
		if driver.fileExists(cached) {
			return cached, nil
		}
	}

	baseURL := driver.assetDownloadBaseURL()
	expectedSHA := strings.ToLower(strings.TrimSpace(spec.pinnedSHA256))
	if expectedSHA == "" {
		fetchedSHA, err := driver.fetchRemoteSHA256(ctx, baseURL+"/"+spec.archiveName+".sha256")
		if err != nil {
			return "", fmt.Errorf("cannot resolve %s checksum from %s (set %s for offline/local builds): %w",
				spec.label, baseURL, spec.envVar, err)
		}
		expectedSHA = fetchedSHA
	}

	cached := driver.cachedAssetPath(spec, expectedSHA)
	if driver.fileExists(cached) {
		return cached, nil
	}

	ui.Progress("downloading %s (%s)", spec.label, spec.archiveName)
	if err := driver.downloadAndUnpackGzip(ctx, baseURL+"/"+spec.archiveName, expectedSHA, cached); err != nil {
		return "", fmt.Errorf("cannot install %s: %w", spec.label, err)
	}
	return cached, nil
}

func (driver *Driver) cachedAssetPath(spec assetSpec, digestHex string) string {
	short := digestHex
	if len(short) > 12 {
		short = short[:12]
	}
	return filepath.Join(driver.assetsDirectory(), short, spec.unpackedName)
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

func (driver *Driver) resolveLocalAsset(path string, spec assetSpec) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("%s=%q is not valid: %w", spec.envVar, path, err)
	}
	info, err := os.Stat(absPath)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s=%q does not name a regular file", spec.envVar, path)
	}
	if !strings.HasSuffix(absPath, ".gz") {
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
	cached := driver.cachedAssetPath(spec, digest)
	if driver.fileExists(cached) {
		return cached, nil
	}
	file, err := os.Open(absPath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if err := unpackGzipReader(file, cached); err != nil {
		return "", fmt.Errorf("cannot unpack %s: %w", absPath, err)
	}
	return cached, nil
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
