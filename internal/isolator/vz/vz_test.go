package vz

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"prison/internal/isolator"
	"prison/internal/isolator/vmdriver"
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
	driver.run = func(ctx context.Context, cmd vmdriver.Command) (int, error) {
		if cmd.Name == helperBin && len(cmd.Arguments) == 1 {
			switch cmd.Arguments[0] {
			case "version":
				_, _ = io.WriteString(cmd.Stdout, expectedHelperVersion+"\n")
				return 0, nil
			case "check":
				_, _ = io.WriteString(cmd.Stdout, "prison-vz ok\n")
				return 0, nil
			}
		}
		_, _ = io.WriteString(cmd.Stderr, "bad command")
		return 1, nil
	}

	if err := driver.Require(context.Background()); err != nil {
		t.Fatalf("Require = %v, want nil", err)
	}

	driver.run = func(ctx context.Context, cmd vmdriver.Command) (int, error) {
		if len(cmd.Arguments) == 1 && cmd.Arguments[0] == "version" {
			_, _ = io.WriteString(cmd.Stdout, "prison-vz 0\n")
			return 0, nil
		}
		_, _ = io.WriteString(cmd.Stdout, "prison-vz ok\n")
		return 0, nil
	}
	err := driver.Require(context.Background())
	if err == nil || !strings.Contains(err.Error(), "prison-vz 0") || !strings.Contains(err.Error(), "make build") {
		t.Fatalf("Require on stale helper version = %v, want version mismatch error", err)
	}

	driver.run = func(ctx context.Context, cmd vmdriver.Command) (int, error) {
		if len(cmd.Arguments) == 1 && cmd.Arguments[0] == "version" {
			_, _ = io.WriteString(cmd.Stdout, expectedHelperVersion+"\n")
			return 0, nil
		}
		_, _ = io.WriteString(cmd.Stderr, "missing com.apple.security.virtualization entitlement")
		return 1, nil
	}
	err = driver.Require(context.Background())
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
			if strings.HasSuffix(r.URL.Path, "/"+buildkitArchiveName) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(bkBytes)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
			}, nil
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

	// 2. Pinned BuildKit SHA-256 is a valid 64-character hex digest.
	if len(buildkitArchiveSHA256) != sha256.Size*2 {
		t.Fatalf("len(buildkitArchiveSHA256) = %d, want %d", len(buildkitArchiveSHA256), sha256.Size*2)
	}
	if _, err := hex.DecodeString(buildkitArchiveSHA256); err != nil {
		t.Fatalf("buildkitArchiveSHA256 invalid hex: %v", err)
	}

	// 3. Test BuildKit verified download + CPIO initramfs assembly.
	bkTarPath, err := driver.ensureCachedDownload(
		context.Background(), "BuildKit", buildkitDownloadURL, buildkitArchiveName, bkSHA)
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
	boxDir := driver.vm.BoxDirectory(boxName)
	writeTestFile(t, filepath.Join(boxDir, vmdriver.BoxRecordFile),
		`{"name":"`+boxName+`","image":"prison/base:aaa","network":"prison","cpus":2,"memory_mib":1024}`)
	writeTestFile(t, filepath.Join(boxDir, processFile), "9999\n")

	// Recycled PID running a different command does not count as running.
	driver.commandLineOf = func(int) string { return "/bin/sleep 100" }
	info, err := driver.Box(context.Background(), boxName)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Exists || info.Running || info.Transport.Ready() {
		t.Fatalf("Box with recycled PID = %+v, want Exists && !Running", info)
	}

	// Matching vm.json command line marks the box running and sets a vsock transport.
	driver.commandLineOf = func(int) string {
		return "/usr/local/bin/prison-vz run --config " + filepath.Join(boxDir, vmConfigFile)
	}
	info, err = driver.Box(context.Background(), boxName)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Running || info.Transport.Kind != isolator.TransportVsock || info.Transport.Address == "" {
		t.Fatalf("Box with live VMM = %+v, want Running with vsock transport", info)
	}

	// Populate a stored image with OCI index.json (without needing an unpacked
	// rootfs.ext4, since ensureDisk packs rootfs.ext4 lazily on Create).
	baseDir := driver.vm.ImageDirectory("prison/base:aaa")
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

	packCommand := buildExt4PackCommand("/mnt/images/prison_box_bbb/oci", "/mnt/images/prison_box_bbb/rootfs.ext4.partial")
	if len(packCommand) != 6 || packCommand[0] != "/bin/sh" || packCommand[1] != "-c" ||
		packCommand[4] != "/mnt/images/prison_box_bbb/oci" ||
		packCommand[5] != "/mnt/images/prison_box_bbb/rootfs.ext4.partial" {
		t.Fatalf("packCommand = %q, want positional arguments", packCommand)
	}
	packScript := packCommand[2]
	if !strings.Contains(packScript, `/usr/local/bin/prison-guest pack-rootfs "$1" "$work" "$2"`) ||
		!strings.Contains(packScript, "mktemp -d /var/lib/buildkit/pack-XXXXXX") {
		t.Errorf("packScript = %q, want mktemp and positional pack-rootfs", packScript)
	}
	tricky := buildExt4PackCommand("/mnt/images/$(id)/oci", "/mnt/images/`id`/disk")
	if strings.Contains(tricky[2], "$(id)") || strings.Contains(tricky[2], "`id`") {
		t.Errorf("packScript interpolated paths into shell script: %q", tricky[2])
	}

	netInfo, err := driver.Network(context.Background(), "prison")
	if err != nil || !netInfo.Exists || !netInfo.HostOnly ||
		netInfo.RequiresHostFirewall || netInfo.Gateway != "" || netInfo.SubnetV4 != "" {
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
	driver.run = func(_ context.Context, cmd vmdriver.Command) (int, error) {
		if len(cmd.Arguments) == 1 && cmd.Arguments[0] == "version" {
			_, _ = io.WriteString(cmd.Stdout, expectedHelperVersion+"\n")
			return 0, nil
		}
		_, _ = io.WriteString(cmd.Stdout, "prison-vz ok (cpus 1-64)")
		return 0, nil
	}

	writeTestFile(t, filepath.Join(driver.builderDirectory(), builderCacheDisk), "cache")
	sections := driver.Doctor(context.Background())
	if len(sections) != 2 {
		t.Fatalf("len(sections) = %d, want 2", len(sections))
	}
	mainEntries := map[string]string{}
	for _, entry := range sections[0].Entries {
		mainEntries[entry.Label] = entry.Value
	}
	if !strings.Contains(mainEntries["prison-vz"], "prison-vz ok (cpus 1-64)") {
		t.Errorf("Doctor prison-vz = %q, want ok status", mainEntries["prison-vz"])
	}
	if !strings.Contains(mainEntries["transport"], "virtio-vsock + virtiofs") {
		t.Errorf("Doctor transport = %q", mainEntries["transport"])
	}
	if !strings.Contains(mainEntries["builder"], "stopped, cache present") {
		t.Errorf("Doctor builder = %q", mainEntries["builder"])
	}
	if sections[1].Title != "disk usage" {
		t.Fatalf("sections[1].Title = %q, want disk usage", sections[1].Title)
	}
	diskEntries := map[string]string{}
	for _, entry := range sections[1].Entries {
		diskEntries[entry.Label] = entry.Value
	}
	for _, label := range []string{"images", "boxes", "builder", "assets"} {
		if diskEntries[label] == "" {
			t.Errorf("disk usage missing %q entry", label)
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
	if doc.ConsoleLogPath != "" {
		t.Errorf("ConsoleLogPath = %q, want empty (shared stdout descriptor)", doc.ConsoleLogPath)
	}
}

func TestVMConfigGoldenJSONAndSwiftSchema(t *testing.T) {
	fullDoc := vzConfigDocument{
		CPUs:           4,
		MemoryMiB:      4096,
		KernelPath:     "/state/assets/kernel-abc123/Image",
		InitrdPath:     "/state/assets/builder-def456/initramfs.cpio.gz",
		CommandLine:    guestBootCmdLine,
		ConsoleLogPath: "/state/boxes/demo/console.log",
		Disks: []vzDiskSpec{
			{Path: "/state/boxes/demo/rootfs.ext4", ReadOnly: false},
			{Path: "/state/boxes/demo/config.disk", ReadOnly: true},
		},
		Shares: []vzShareSpec{
			{Tag: "fs0", Path: "/Users/dev/project", ReadOnly: false},
		},
		VsockPath: "/tmp/pz-501/demo.sock",
		BrokerRelay: &vzBrokerRelaySpec{
			VsockPort:      8787,
			UnixSocketPath: "/state/broker-proxy.sock",
		},
		EnableNAT: true,
	}
	gotBytes, err := json.MarshalIndent(fullDoc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	gotBytes = append(gotBytes, '\n')

	goldenPath := filepath.Join("testdata", "vm_config.golden.json")
	wantBytes, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("vzConfigDocument JSON does not match %s:\ngot:\n%s\nwant:\n%s",
			goldenPath, gotBytes, wantBytes)
	}
	if bytes.Contains(gotBytes, []byte("readyFile")) {
		t.Fatal("vzConfigDocument JSON unexpectedly contains readyFile")
	}

	if runtime.GOOS != "darwin" {
		return
	}
	swiftc, err := exec.LookPath("swiftc")
	if err != nil {
		t.Skip("swiftc not available on PATH")
	}
	swiftDir := filepath.Join("..", "..", "..", "cmd", "prison-vz")
	swiftFiles, err := filepath.Glob(filepath.Join(swiftDir, "*.swift"))
	if err != nil || len(swiftFiles) == 0 {
		t.Fatalf("no Swift sources found in %s: %v", swiftDir, err)
	}
	helperOut := filepath.Join(t.TempDir(), "prison-vz")
	moduleCache := filepath.Join(t.TempDir(), "swift-module-cache")
	compileArgs := append([]string{
		"-module-cache-path", moduleCache,
		"-framework", "Virtualization",
		"-framework", "Security",
		"-o", helperOut,
	}, swiftFiles...)
	if output, err := exec.Command(swiftc, compileArgs...).CombinedOutput(); err != nil {
		t.Fatalf("swiftc compile failed: %v\n%s", err, output)
	}

	versionOut, err := exec.Command(helperOut, "version").CombinedOutput()
	if err != nil {
		t.Fatalf("prison-vz version failed: %v\n%s", err, versionOut)
	}
	if got := strings.TrimSpace(string(versionOut)); got != expectedHelperVersion {
		t.Fatalf("prison-vz version = %q, want %q", got, expectedHelperVersion)
	}

	if output, err := exec.Command(helperOut, "validate-config", "--config", goldenPath).CombinedOutput(); err != nil {
		t.Fatalf("validate-config(golden) failed: %v\n%s", err, output)
	}

	boxDoc := vzBoxConfiguration(
		boxRecord{Name: "box-1", CPUs: 2, MemoryMiB: 2048},
		"/kernel/Image", "/boxes/box-1", "/tmp/box-1.sock", "/state/proxy.sock", 8787,
	)
	boxJSON, err := json.MarshalIndent(boxDoc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	boxConfigPath := filepath.Join(t.TempDir(), "box.json")
	writeTestFile(t, boxConfigPath, string(boxJSON))
	if output, err := exec.Command(helperOut, "validate-config", "--config", boxConfigPath).CombinedOutput(); err != nil {
		t.Fatalf("validate-config(box) failed: %v\n%s", err, output)
	}

	// Unknown keys such as the removed `readyFile` or unknown nested fields
	// must fail validation.
	for name, body := range map[string]string{
		"top-level": strings.Replace(string(wantBytes), `"enableNAT": true`, `"enableNAT": true, "readyFile": "/tmp/vz.ready"`, 1),
		"disk":      strings.Replace(string(wantBytes), `"readOnly": false`, `"readOnly": false, "extra": 1`, 1),
		"share":     strings.Replace(string(wantBytes), `"tag": "fs0"`, `"tag": "fs0", "extra": 1`, 1),
		"relay":     strings.Replace(string(wantBytes), `"vsockPort": 8787`, `"vsockPort": 8787, "extra": 1`, 1),
	} {
		staleConfigPath := filepath.Join(t.TempDir(), name+".json")
		writeTestFile(t, staleConfigPath, body)
		if err := exec.Command(helperOut, "validate-config", "--config", staleConfigPath).Run(); err == nil {
			t.Fatalf("validate-config accepted unknown %s key, want failure", name)
		}
	}

	// Overflowing `memoryMiB` must fail validation with an error.
	overflowConfigPath := filepath.Join(t.TempDir(), "overflow.json")
	writeTestFile(t, overflowConfigPath, strings.Replace(string(wantBytes), `"memoryMiB": 4096`, `"memoryMiB": 18446744073709551615`, 1))
	if err := exec.Command(helperOut, "validate-config", "--config", overflowConfigPath).Run(); err == nil {
		t.Fatal("validate-config accepted overflowing memoryMiB, want failure")
	}

	// Non-nil `brokerRelay` with zero port or empty socket path must fail.
	for name, body := range map[string]string{
		"zero-port":    strings.Replace(string(wantBytes), `"vsockPort": 8787`, `"vsockPort": 0`, 1),
		"empty-socket": strings.Replace(string(wantBytes), `"unixSocketPath": "/state/broker-proxy.sock"`, `"unixSocketPath": ""`, 1),
	} {
		invalidRelayPath := filepath.Join(t.TempDir(), name+".json")
		writeTestFile(t, invalidRelayPath, body)
		if err := exec.Command(helperOut, "validate-config", "--config", invalidRelayPath).Run(); err == nil {
			t.Fatalf("validate-config accepted invalid brokerRelay (%s), want failure", name)
		}
	}
}

func TestParseDarwinProcArgs2(t *testing.T) {
	var raw bytes.Buffer
	_ = binary.Write(&raw, binary.LittleEndian, int32(4))
	raw.WriteString("/usr/local/bin/prison-vz")
	raw.Write([]byte{0, 0, 0})
	raw.WriteString("/usr/local/bin/prison-vz\x00run\x00--config\x00/state/boxes/demo/vm.json\x00")
	raw.WriteString("SECRET_ENV=ignored\x00")

	got := parseDarwinProcArgs2(raw.Bytes())
	want := "/usr/local/bin/prison-vz run --config /state/boxes/demo/vm.json"
	if got != want {
		t.Fatalf("parseDarwinProcArgs2 = %q, want %q", got, want)
	}
	if parseDarwinProcArgs2(nil) != "" {
		t.Error("parseDarwinProcArgs2(nil) != empty")
	}
	if runtime.GOOS == "darwin" {
		if cmdline := processCommandLine(os.Getpid()); cmdline == "" {
			t.Error("processCommandLine(os.Getpid()) = empty on darwin")
		}
	}
}

func TestBuilderLeasesBlockReleaseBuilder(t *testing.T) {
	driver := New(Options{StateDirectory: t.TempDir()})
	driver.tempDir = t.TempDir()
	driver.commandLineOf = func(int) string { return "" }

	release1, err := driver.acquireBuilderLease()
	if err != nil {
		t.Fatalf("acquireBuilderLease 1: %v", err)
	}
	release2, err := driver.acquireBuilderLease()
	if err != nil {
		release1()
		t.Fatalf("acquireBuilderLease 2: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := driver.ReleaseBuilder(canceledCtx); !errors.Is(err, context.Canceled) {
		release2()
		release1()
		t.Fatalf("ReleaseBuilder(canceled) = %v, want context.Canceled", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- driver.ReleaseBuilder(context.Background())
	}()

	select {
	case err := <-done:
		release2()
		release1()
		t.Fatalf("ReleaseBuilder returned early with 2 leases held: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	release1()
	select {
	case err := <-done:
		release2()
		t.Fatalf("ReleaseBuilder returned early with 1 lease held: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	release2()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ReleaseBuilder after lease release = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReleaseBuilder did not unblock after all leases were released")
	}
}

func TestPrisonBuilderScriptGuardsCacheFormat(t *testing.T) {
	for _, want := range []string{
		"dd if=/dev/vdc bs=4096 count=16",
		`tr -d '\000' | wc -c`,
		"e2fsck -p /dev/vdc",
	} {
		if !strings.Contains(prisonBuilderScript, want) {
			t.Errorf("prisonBuilderScript missing %q", want)
		}
	}
	if strings.Contains(prisonBuilderScript, "dumpe2fs") {
		t.Error("prisonBuilderScript must not rely on dumpe2fs from e2fsprogs-extra")
	}
}

func TestNormalizeCPIOPathRejectsParentTraversal(t *testing.T) {
	for _, raw := range []string{"", ".", "..", "../escape", "a/../../escape"} {
		if got := normalizeCPIOPath(raw); got != "" {
			t.Errorf("normalizeCPIOPath(%q) = %q, want empty", raw, got)
		}
	}
	if got := normalizeCPIOPath("./bin/sh"); got != "bin/sh" {
		t.Errorf("normalizeCPIOPath(./bin/sh) = %q, want bin/sh", got)
	}
}

func fakeKernelImageWithConfig(t *testing.T, kernelConfig string) []byte {
	t.Helper()
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := io.WriteString(gz, kernelConfig); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	var image bytes.Buffer
	image.WriteString("FAKE_ARM64_KERNEL")
	image.WriteString("IKCFG_ST")
	image.Write(gzBuf.Bytes())
	image.WriteString("IKCFG_ED")
	return image.Bytes()
}

func TestEnsureKernelPathVerifiesVirtioFSOnCachedAndDownloaded(t *testing.T) {
	badKernel := fakeKernelImageWithConfig(t, "CONFIG_VIRTIO_BLK=y\n")
	goodKernel := fakeKernelImageWithConfig(t, "CONFIG_VIRTIO_FS=y\n")

	// Cached pinned kernel missing CONFIG_VIRTIO_FS=y fails and is removed.
	pinnedSHA := strings.Repeat("b", 64)
	pinnedDriver := New(Options{
		StateDirectory:     t.TempDir(),
		PinnedKernelSHA256: pinnedSHA,
	})
	pinnedDriver.getenv = func(string) string { return "" }
	cached := pinnedDriver.cachedKernelPath(pinnedSHA)
	if err := os.MkdirAll(filepath.Dir(cached), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, badKernel, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := pinnedDriver.ensureKernelPath(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "CONFIG_VIRTIO_FS=y") {
		t.Fatalf("ensureKernelPath(bad cached) = %v, want CONFIG_VIRTIO_FS error", err)
	}
	if vmdriver.PathExists(cached) {
		t.Fatalf("invalid cached kernel %s was not removed", cached)
	}

	// Valid cached pinned kernel succeeds without network calls.
	if err := os.WriteFile(cached, goodKernel, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := pinnedDriver.ensureKernelPath(context.Background()); err != nil || got != cached {
		t.Fatalf("ensureKernelPath(good cached) = %q, %v, want %q, nil", got, err, cached)
	}

	// Downloaded kernel missing CONFIG_VIRTIO_FS=y fails and is removed.
	compressedBad, badSHA := gzipBytes(t, string(badKernel))
	downloadDriver := New(Options{
		StateDirectory: t.TempDir(),
		Version:        "v1.0.0",
	})
	downloadDriver.getenv = func(string) string { return "" }
	downloadDriver.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/linux-arm64.gz.sha256"):
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(badSHA + "  linux-arm64.gz\n")),
				}, nil
			case strings.HasSuffix(r.URL.Path, "/linux-arm64.gz"):
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(compressedBad)),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("not found")),
				}, nil
			}
		}),
	}
	if _, err := downloadDriver.ensureKernelPath(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "CONFIG_VIRTIO_FS=y") {
		t.Fatalf("ensureKernelPath(bad download) = %v, want CONFIG_VIRTIO_FS error", err)
	}
	downloadedCached := downloadDriver.cachedKernelPath(badSHA)
	if vmdriver.PathExists(downloadedCached) {
		t.Fatalf("invalid downloaded kernel %s was not removed", downloadedCached)
	}
}

func TestPruneStaleAssetsKeepsLocalGzipKernelAndDeleteBuilderLocks(t *testing.T) {
	localGzBytes, localSHA := gzipBytes(t, "local-override-kernel")
	embeddedGzBytes, embeddedSHA := gzipBytes(t, "embedded-kernel")
	pinnedSHA := strings.Repeat("c", 64)

	localKernelFile := filepath.Join(t.TempDir(), "custom-linux.gz")
	if err := os.WriteFile(localKernelFile, localGzBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	driver := New(Options{
		StateDirectory:     t.TempDir(),
		PinnedKernelSHA256: pinnedSHA,
		Kernel: fstest.MapFS{
			kernelArchiveAsset: {Data: embeddedGzBytes},
		},
	})
	driver.tempDir = t.TempDir()
	driver.commandLineOf = func(int) string { return "" }
	driver.getenv = func(name string) string {
		if name == kernelAssetEnv {
			return localKernelFile
		}
		return ""
	}

	localUnpacked, err := driver.ensureKernelPath(context.Background())
	if err != nil {
		t.Fatalf("ensureKernelPath(local .gz) = %v", err)
	}
	embeddedUnpacked := driver.cachedKernelPath(embeddedSHA)
	pinnedUnpacked := driver.cachedKernelPath(pinnedSHA)
	staleUnpacked := driver.cachedKernelPath("deadbeef00001111")
	writeTestFile(t, embeddedUnpacked, "embedded")
	writeTestFile(t, pinnedUnpacked, "pinned")
	writeTestFile(t, staleUnpacked, "stale")

	if !driver.pruneStaleAssets() {
		t.Fatal("pruneStaleAssets = false, want true")
	}
	if !vmdriver.PathExists(localUnpacked) {
		t.Errorf("local PRISON_VZ_KERNEL cache %s (%s) was pruned", localUnpacked, localSHA[:12])
	}
	if !vmdriver.PathExists(embeddedUnpacked) {
		t.Errorf("embedded kernel cache %s was pruned", embeddedUnpacked)
	}
	if !vmdriver.PathExists(pinnedUnpacked) {
		t.Errorf("pinned kernel cache %s was pruned", pinnedUnpacked)
	}
	if vmdriver.PathExists(filepath.Dir(staleUnpacked)) {
		t.Errorf("stale kernel cache %s still exists", staleUnpacked)
	}

	// DeleteBuilder does not prune assets while a builder lease is active or
	// when waiting for leases is canceled.
	writeTestFile(t, filepath.Join(driver.builderDirectory(), builderCacheDisk), "cache")
	writeTestFile(t, staleUnpacked, "stale")
	releaseLease, err := driver.acquireBuilderLease()
	if err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if deleted, err := driver.DeleteBuilder(cancelCtx); !errors.Is(err, context.DeadlineExceeded) || deleted {
		releaseLease()
		t.Fatalf("DeleteBuilder(held lease, timeout) = %v, %v, want false, DeadlineExceeded", deleted, err)
	}
	if !vmdriver.PathExists(staleUnpacked) {
		releaseLease()
		t.Error("DeleteBuilder pruned stale assets before builder lease released")
	}
	releaseLease()
	if deleted, err := driver.DeleteBuilder(context.Background()); err != nil || !deleted {
		t.Fatalf("DeleteBuilder(after lease release) = %v, %v, want true, nil", deleted, err)
	}
	if vmdriver.PathExists(filepath.Dir(staleUnpacked)) {
		t.Errorf("stale kernel cache %s was not pruned after DeleteBuilder", staleUnpacked)
	}

	// DeleteBuilder acquires lockBuilder before inspecting builderDir.
	unlock, err := driver.lockBuilder()
	if err != nil {
		t.Fatal(err)
	}
	type deleteResult struct {
		deleted bool
		err     error
	}
	done := make(chan deleteResult, 1)
	go func() {
		deleted, err := driver.DeleteBuilder(context.Background())
		done <- deleteResult{deleted: deleted, err: err}
	}()
	select {
	case res := <-done:
		unlock()
		t.Fatalf("DeleteBuilder returned before lockBuilder release: %+v", res)
	case <-time.After(60 * time.Millisecond):
	}
	writeTestFile(t, filepath.Join(driver.builderDirectory(), builderCacheDisk), "cache")
	unlock()

	select {
	case res := <-done:
		if res.err != nil || !res.deleted {
			t.Fatalf("DeleteBuilder = %+v, want deleted=true, err=nil", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DeleteBuilder did not unblock after lockBuilder release")
	}
	if vmdriver.PathExists(driver.builderDirectory()) {
		t.Errorf("builder directory %s still exists after DeleteBuilder", driver.builderDirectory())
	}
}

type parsedCPIOEntry struct {
	name string
	mode uint32
}

func parseCPIOEntries(t *testing.T, data []byte) []parsedCPIOEntry {
	t.Helper()
	var entries []parsedCPIOEntry
	offset := 0
	for offset < len(data) {
		if offset+110 > len(data) {
			t.Fatalf("truncated cpio header at offset %d", offset)
		}
		header := string(data[offset : offset+110])
		if header[:6] != cpioMagic {
			t.Fatalf("invalid cpio magic %q at offset %d", header[:6], offset)
		}
		mode, err := strconv.ParseUint(header[14:22], 16, 32)
		if err != nil {
			t.Fatal(err)
		}
		fileSize, err := strconv.ParseUint(header[54:62], 16, 32)
		if err != nil {
			t.Fatal(err)
		}
		nameSize, err := strconv.ParseUint(header[94:102], 16, 32)
		if err != nil {
			t.Fatal(err)
		}
		nameStart := offset + 110
		nameEnd := nameStart + int(nameSize)
		if nameEnd > len(data) {
			t.Fatalf("truncated cpio name at offset %d", offset)
		}
		name := strings.TrimSuffix(string(data[nameStart:nameEnd]), "\x00")
		if name == "TRAILER!!!" {
			break
		}
		entries = append(entries, parsedCPIOEntry{name: name, mode: uint32(mode)})
		offset = (nameEnd + 3) &^ 3
		offset += int(fileSize)
		offset = (offset + 3) &^ 3
	}
	return entries
}

func TestCPIOWriterPreservesExplicitDirPermissions(t *testing.T) {
	var out bytes.Buffer
	writer := newCPIOWriter(&out)

	if err := writer.WriteFile("tmp/a.txt", 0o644, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteDir("tmp", 0o1777); err != nil {
		t.Fatal(err)
	}
	// Duplicate call with the same mode does not emit another header.
	if err := writer.WriteDir("tmp", 0o1777); err != nil {
		t.Fatal(err)
	}
	// Later child file does not revert the parent directory back to 0755.
	if err := writer.WriteFile("tmp/b.txt", 0o644, []byte("world")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	entries := parseCPIOEntries(t, out.Bytes())
	var tmpModes []uint32
	for _, entry := range entries {
		if entry.name == "tmp" {
			tmpModes = append(tmpModes, entry.mode)
		}
	}
	want := []uint32{cpioModeDir | 0o755, cpioModeDir | 0o1777}
	if len(tmpModes) != len(want) || tmpModes[0] != want[0] || tmpModes[1] != want[1] {
		t.Fatalf("tmp dir modes = %#o, want %#o (entries=%+v)", tmpModes, want, entries)
	}
}
