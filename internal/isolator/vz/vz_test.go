package vz

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/isolator"
	"prison/internal/isolator/ocilayout"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func gzipBytes(t *testing.T, payload string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRequireAndHelperResolution(t *testing.T) {
	dir := t.TempDir()
	prisonBin := filepath.Join(dir, "bin", "prison")
	helperBin := filepath.Join(dir, "bin", "prison-vz")
	writeTestFile(t, prisonBin, "")
	writeTestFile(t, helperBin, "")

	driver := New(Options{
		StateDirectory: filepath.Join(dir, "state"),
		Executable:     prisonBin,
	})
	driver.getenv = func(string) string { return "" }
	driver.run = func(ctx context.Context, cmd hostCommand) (string, string, int, error) {
		if cmd.name == helperBin && len(cmd.arguments) == 1 && cmd.arguments[0] == "check" {
			return "prison-vz ok\n", "", 0, nil
		}
		return "", "bad check", 1, nil
	}

	if err := driver.Require(context.Background()); err != nil {
		t.Fatalf("Require = %v, want nil", err)
	}

	driver.run = func(context.Context, hostCommand) (string, string, int, error) {
		return "", "missing com.apple.security.virtualization entitlement", 1, nil
	}
	err := driver.Require(context.Background())
	if err == nil || !strings.Contains(err.Error(), "entitlement") {
		t.Fatalf("Require on failing check = %v, want entitlement error", err)
	}
}

func TestSocketPathsStayWithinDarwinLimit(t *testing.T) {
	deepState := filepath.Join(t.TempDir(), strings.Repeat("very-long-segment-", 8))
	driver := New(Options{StateDirectory: deepState})
	driver.tempDir = t.TempDir()

	boxSock, err := driver.boxSocketPath("my-forty-character-project-slug-name-abcdef123456.prison")
	if err != nil {
		t.Fatalf("boxSocketPath: %v", err)
	}
	if len(boxSock) > darwinUnixSocketLimit {
		t.Errorf("len(boxSock) = %d (%s), want <= %d", len(boxSock), boxSock, darwinUnixSocketLimit)
	}
	builderSock, err := driver.builderSocketPath()
	if err != nil {
		t.Fatalf("builderSocketPath: %v", err)
	}
	if len(builderSock) > darwinUnixSocketLimit {
		t.Errorf("len(builderSock) = %d (%s), want <= %d", len(builderSock), builderSock, darwinUnixSocketLimit)
	}
}

func TestAssetsDownloadVerifyAndRejectTampering(t *testing.T) {
	compressed, expectedSHA := gzipBytes(t, "fake-arm64-linux-kernel")
	stateDir := t.TempDir()

	driver := New(Options{StateDirectory: stateDir, Version: "v0.10.0"})
	driver.getenv = func(string) string { return "" }
	driver.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/linux-arm64.gz.sha256"):
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(expectedSHA + "  linux-arm64.gz\n")),
				}, nil
			case strings.HasSuffix(r.URL.Path, "/linux-arm64.gz"):
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(compressed)),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("not found")),
				}, nil
			}
		}),
	}

	unpacked, err := driver.ensureKernelPath(context.Background())
	if err != nil {
		t.Fatalf("ensureKernelPath: %v", err)
	}
	content, err := os.ReadFile(unpacked)
	if err != nil || string(content) != "fake-arm64-linux-kernel" {
		t.Fatalf("kernel content = %q, %v", content, err)
	}

	// Tampered SHA-256 is rejected before unpacking.
	badDriver := New(Options{StateDirectory: t.TempDir(), Version: "v0.10.0"})
	badDriver.getenv = func(string) string { return "" }
	badDriver.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, ".sha256") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(strings.Repeat("0", 64) + "\n")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(compressed)),
			}, nil
		}),
	}
	if _, err := badDriver.ensureKernelPath(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("tampered asset = %v, want SHA-256 mismatch", err)
	}
}

func TestLocalGzipAssetOverride(t *testing.T) {
	compressed, _ := gzipBytes(t, "local-builder-ext4")
	localArchive := filepath.Join(t.TempDir(), "builder-arm64.ext4.gz")
	if err := os.WriteFile(localArchive, compressed, 0o644); err != nil {
		t.Fatal(err)
	}

	driver := New(Options{StateDirectory: t.TempDir()})
	driver.getenv = func(name string) string {
		if name == builderAssetEnv {
			return localArchive
		}
		return ""
	}
	path, err := driver.ensureBuilderRootfsPath(context.Background())
	if err != nil {
		t.Fatalf("ensureBuilderRootfsPath: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "local-builder-ext4" {
		t.Fatalf("unpacked override = %q, %v", got, err)
	}
}

func TestBoxProcessVerificationAndImageListing(t *testing.T) {
	stateDir := t.TempDir()
	driver := New(Options{StateDirectory: stateDir})
	driver.tempDir = t.TempDir()

	boxName := "demo-abcdef123456.prison"
	boxDir := driver.boxDirectory(boxName)
	writeTestFile(t, filepath.Join(boxDir, boxRecordFile),
		`{"name":"`+boxName+`","image":"prison/base:aaa","network":"prison","cpus":2,"memory_mib":1024}`)
	writeTestFile(t, filepath.Join(boxDir, processFile), "9999\n")

	// Recycled PID running a different command does not count as running.
	driver.commandLineOf = func(int) string { return "/bin/sleep 100" }
	info, err := driver.Box(context.Background(), boxName)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Exists || info.Running || info.VsockSocket != "" {
		t.Fatalf("Box with recycled PID = %+v, want Exists && !Running", info)
	}

	// Matching vm.json command line marks the box running and populates VsockSocket.
	driver.commandLineOf = func(int) string {
		return "/usr/local/bin/prison-vz run --config " + filepath.Join(boxDir, vmConfigFile)
	}
	info, err = driver.Box(context.Background(), boxName)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Running || info.VsockSocket == "" {
		t.Fatalf("Box with live VMM = %+v, want Running && VsockSocket", info)
	}

	// Populate a stored image with OCI index.json (without needing an unpacked
	// rootfs.ext4, since ensureDisk packs rootfs.ext4 lazily on Create).
	baseDir := driver.imageDirectory("prison/base:aaa")
	writeTestFile(t, filepath.Join(baseDir, ocilayout.LayoutDirectory, "index.json"),
		`{"manifests":[{"digest":"sha256:`+strings.Repeat("c", 64)+`"}]}`)
	writeTestFile(t, filepath.Join(baseDir, ocilayout.TagFileName), "prison/base:aaa\n")

	images, err := driver.ListImages(context.Background())
	if err != nil || len(images) != 1 || images[0] != "prison/base:aaa" {
		t.Fatalf("ListImages = %v, %v, want [prison/base:aaa]", images, err)
	}

	args, err := driver.builderBuildctlArguments(isolator.BuildSpec{
		Tag:        "prison/box:bbb",
		Dockerfile: "sub/Dockerfile",
		Args:       map[string]string{"PRISON_BASE": "prison/base:aaa"},
		NoCache:    true,
	}, "/mnt/staging/job-1/context", "/mnt/images/prison_box_bbb/oci.partial")
	if err != nil {
		t.Fatalf("builderBuildctlArguments: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--no-cache",
		"--local dockerfile=/mnt/staging/job-1/context/sub",
		"--oci-layout image1=/mnt/images/prison_base_aaa/oci",
		"context:prison/base:aaa=oci-layout://image1@sha256:cccc",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("buildctl args = %q, want %q", joined, want)
		}
	}

	netInfo, err := driver.Network(context.Background(), "prison")
	if err != nil || !netInfo.Exists || !netInfo.HostOnly || netInfo.Gateway != "" || netInfo.SubnetV4 != "" {
		t.Fatalf("Network = %+v, %v, want pure-vsock host-only network", netInfo, err)
	}
}

func TestDoctorAndDeleteBuilder(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "prison-vz")
	writeTestFile(t, helper, "")

	driver := New(Options{
		StateDirectory: filepath.Join(dir, "state"),
		Executable:     filepath.Join(dir, "prison"),
	})
	driver.tempDir = t.TempDir()
	driver.getenv = func(string) string { return "" }
	driver.commandLineOf = func(int) string { return "" }
	driver.run = func(context.Context, hostCommand) (string, string, int, error) {
		return "prison-vz ok (cpus 1-64)", "", 0, nil
	}

	writeTestFile(t, filepath.Join(driver.builderDirectory(), builderCacheDisk), "cache")
	var report bytes.Buffer
	driver.Doctor(context.Background(), &report)
	for _, want := range []string{
		"prison-vz ok (cpus 1-64)",
		"virtio-vsock + virtiofs",
		"stopped, cache present",
		"disk usage",
		"images",
		"boxes",
		"builder",
	} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("Doctor = %q, want %q", report.String(), want)
		}
	}

	deleted, err := driver.DeleteBuilder(context.Background())
	if err != nil || !deleted {
		t.Fatalf("DeleteBuilder = %v, %v, want true, nil", deleted, err)
	}
	deletedAgain, err := driver.DeleteBuilder(context.Background())
	if err != nil || deletedAgain {
		t.Fatalf("second DeleteBuilder = %v, %v, want false, nil", deletedAgain, err)
	}
}
