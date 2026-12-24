package vz

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"prison/internal/isolator"
	"prison/internal/isolator/vmstore"
	"prison/internal/ocilayout"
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

	var progress []string
	driver := New(Options{
		StateDirectory: stateDir,
		Version:        "v0.10.0",
		Progress: func(format string, arguments ...any) {
			progress = append(progress, fmt.Sprintf(format, arguments...))
		},
	})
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
	if len(progress) != 1 || !strings.Contains(progress[0], "downloading guest kernel") {
		t.Fatalf("progress = %v, want guest kernel download notice", progress)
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

func TestEmbeddedKernelAndBuilderInitramfsAssembly(t *testing.T) {
	kernelCompressed, _ := gzipBytes(t, "embedded-arm64-kernel")

	makeTarGz := func(files map[string]string) ([]byte, string) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for name, body := range files {
			if err := tw.WriteHeader(&tar.Header{
				Name:     name,
				Mode:     0o755,
				Size:     int64(len(body)),
				Typeflag: tar.TypeReg,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(buf.Bytes())
		return buf.Bytes(), hex.EncodeToString(sum[:])
	}

	alpineBytes, alpineSHA := makeTarGz(map[string]string{"bin/busybox": "busybox-bin"})
	bkBytes, bkSHA := makeTarGz(map[string]string{
		"bin/buildkitd": "buildkitd-bin",
		"bin/buildctl":  "buildctl-bin",
	})

	driver := New(Options{
		StateDirectory: t.TempDir(),
		Kernel: fstest.MapFS{
			kernelArchiveAsset: {Data: kernelCompressed},
			"version":          {Data: []byte("6.18.54\n")},
		},
		GuestAssets: fstest.MapFS{
			embeddedGuestRelPath: {Data: []byte("prison-guest-elf")},
		},
	})
	driver.getenv = func(string) string { return "" }

	// Seed the Alpine tarball in downloads cache (since alpineMinirootfsSHA256
	// is pinned to the real Alpine 3.22.2 hash) and serve BuildKit via mock HTTP.
	if err := os.MkdirAll(driver.downloadsDirectory(), 0o700); err != nil {
		t.Fatal(err)
	}
	alpineTarPath := filepath.Join(driver.downloadsDirectory(), "alpine-test.tar.gz")
	if err := os.WriteFile(alpineTarPath, alpineBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = alpineSHA

	driver.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(r.URL.Host, "api.github.com"):
				body := `{"assets":[{"name":"` + buildkitArchiveName + `","digest":"sha256:` + bkSHA + `"}]}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			case strings.HasSuffix(r.URL.Path, "/"+buildkitArchiveName):
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(bkBytes)),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("not found")),
				}, nil
			}
		}),
	}

	// 1. Embedded kernel unpacks without hitting network.
	kernelPath, err := driver.ensureKernelPath(context.Background())
	if err != nil {
		t.Fatalf("ensureKernelPath(embedded): %v", err)
	}
	gotKernel, err := os.ReadFile(kernelPath)
	if err != nil || string(gotKernel) != "embedded-arm64-kernel" {
		t.Fatalf("embedded kernel = %q, %v", gotKernel, err)
	}

	// 2. Test BuildKit metadata + download + CPIO initramfs assembly.
	resolvedBKSHA, err := driver.resolveBuildKitSHA256(context.Background())
	if err != nil || resolvedBKSHA != bkSHA {
		t.Fatalf("resolveBuildKitSHA256 = %q, %v, want %s", resolvedBKSHA, err, bkSHA)
	}
	bkTarPath, err := driver.ensureCachedDownload(
		context.Background(), "BuildKit", buildkitDownloadURL, buildkitArchiveName, resolvedBKSHA)
	if err != nil {
		t.Fatalf("ensureCachedDownload(BuildKit): %v", err)
	}
	initrdOut := filepath.Join(t.TempDir(), "initramfs.cpio.gz")
	if err := assembleBuilderInitramfs(alpineTarPath, bkTarPath, []byte("prison-guest-elf"), initrdOut); err != nil {
		t.Fatalf("assembleBuilderInitramfs: %v", err)
	}

	f, err := os.Open(initrdOut)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	rawCPIO, err := io.ReadAll(gz)
	gz.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"070701",
		"bin/busybox",
		"usr/local/bin/buildkitd",
		"usr/local/bin/buildctl",
		"usr/local/bin/prison-guest",
		"usr/local/bin/prison-builder",
		"TRAILER!!!",
	} {
		if !bytes.Contains(rawCPIO, []byte(want)) {
			t.Errorf("initramfs cpio missing %q", want)
		}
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
		"type=oci,tar=false,compression=uncompressed,dest=/mnt/images/prison_box_bbb/oci.partial,name=prison/box:bbb",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("buildctl args = %q, want %q", joined, want)
		}
	}

	packScript := buildExt4PackScript("/mnt/images/prison_box_bbb/oci", "/mnt/images/prison_box_bbb/rootfs.ext4.partial")
	if !strings.Contains(packScript, "/usr/local/bin/prison-guest pack-rootfs") ||
		!strings.Contains(packScript, "mktemp -d /var/lib/buildkit/pack-XXXXXX") {
		t.Errorf("packScript = %q, want mktemp and prison-guest pack-rootfs", packScript)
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

func TestCPIOWriterRefusesOversizedEntry(t *testing.T) {
	var out bytes.Buffer
	w := newCPIOWriter(&out)
	err := w.WriteFileFromReader("huge.bin", 0o644, math.MaxUint32+1, bytes.NewReader(nil))
	if err == nil {
		t.Fatal("WriteFileFromReader(>4GiB) = nil, want error")
	}
}

func TestEnsureSecureSocketDirRejectsSymlink(t *testing.T) {
	base := t.TempDir()
	realDir := t.TempDir()
	driver := New(Options{StateDirectory: t.TempDir()})
	linkPath := filepath.Join(base, fmt.Sprintf("pz-%d", driver.uid))
	if err := os.Symlink(realDir, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := driver.ensureSecureSocketDir(base); err == nil {
		t.Fatal("ensureSecureSocketDir(symlink) = nil, want error")
	}
}

func TestOptionsReleaseMetadataOverrides(t *testing.T) {
	stateDir := t.TempDir()
	sha := strings.Repeat("a", 64)
	driver := New(Options{
		StateDirectory:     stateDir,
		ReleaseTag:         "v1.2.3",
		PinnedKernelSHA256: sha,
	})
	driver.getenv = func(string) string { return "" }

	if got := driver.assetDownloadBaseURL(); got != defaultReleasesURL+"/download/v1.2.3" {
		t.Errorf("assetDownloadBaseURL = %q, want v1.2.3 release URL", got)
	}
	cached := driver.cachedKernelPath(sha)
	writeTestFile(t, cached, "cached-kernel")
	if got, err := driver.ensureKernelPath(context.Background()); err != nil || got != cached {
		t.Errorf("ensureKernelPath = %q, %v, want %q, nil", got, err, cached)
	}
}

func TestVZBoxConfigurationAttachesExtraDisks(t *testing.T) {
	record := boxRecord{
		Name:      "demo-1234567890ab.prison",
		CPUs:      4,
		MemoryMiB: 4096,
		Disks: []vmstore.BoxDisk{
			{Source: "/state/workspace.ext4", Device: "/dev/vdc", Target: "/workspace"},
			{Source: "/state/extra.ext4", Device: "/dev/vdd", Target: "/data", ReadOnly: true},
		},
	}
	doc := vzBoxConfiguration(
		record, "/kernel/Image", "/boxes/demo", "/tmp/demo.sock",
		"/state/broker-proxy.sock", 8787,
	)
	if len(doc.Disks) != 4 {
		t.Fatalf("len(Disks) = %d, want 4", len(doc.Disks))
	}
	want := []vzDiskSpec{
		{Path: "/boxes/demo/rootfs.ext4", ReadOnly: false},
		{Path: "/boxes/demo/config.disk", ReadOnly: true},
		{Path: "/state/workspace.ext4", ReadOnly: false},
		{Path: "/state/extra.ext4", ReadOnly: true},
	}
	for index, wantDisk := range want {
		if doc.Disks[index] != wantDisk {
			t.Errorf("Disks[%d] = %+v, want %+v", index, doc.Disks[index], wantDisk)
		}
	}
}
