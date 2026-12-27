package vmdriver

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"prison/internal/isolator"
	"prison/internal/machine"
	"prison/internal/ocilayout"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func seedOCILayout(t *testing.T, store ocilayout.Store, tag, digestChar string) {
	t.Helper()
	layoutDir := store.LayoutPath(tag)
	configDigest := "sha256:" + strings.Repeat("c", 64)
	manifestDigest := "sha256:" + strings.Repeat(digestChar, 64)
	writeFile(t, filepath.Join(layoutDir, "index.json"),
		`{"manifests":[{"digest":"`+manifestDigest+`"}]}`)
	writeFile(t, filepath.Join(layoutDir, "blobs", "sha256", strings.Repeat(digestChar, 64)),
		`{"config":{"digest":"`+configDigest+`"},"layers":[]}`)
	writeFile(t, filepath.Join(layoutDir, "blobs", "sha256", strings.Repeat("c", 64)),
		`{"config":{"Env":["PATH=/usr/bin"]}}`)
	writeFile(t, filepath.Join(store.ImageDir(tag), ocilayout.TagFileName), tag+"\n")
}

func TestCoreBoxLifecycleAndStorage(t *testing.T) {
	stateDir := t.TempDir()
	running := map[string]bool{}
	var booted []string
	var stopped []string

	core := New(Options[BoxRecord]{
		DriverName:     "test-vm",
		StateDirectory: stateDir,
		Hooks: Hooks[BoxRecord]{
			IsRunning: func(name string) bool { return running[name] },
			Transport: func(record BoxRecord) isolator.BoxTransport {
				return isolator.BoxTransport{
					Kind:    isolator.TransportVsock,
					Address: "/tmp/" + record.Name + ".sock",
				}
			},
			VsockPath: func(name string) (string, error) {
				return "/tmp/" + name + ".sock", nil
			},
			EnsureDisk: func(_ context.Context, tag string, _ io.Writer) (string, error) {
				disk := filepath.Join(stateDir, "packed.ext4")
				writeFile(t, disk, "disk-data")
				return disk, nil
			},
			PrepareRecord: func(base BoxRecord) (BoxRecord, error) {
				return base, nil
			},
			ConfigureMachine: func(_ BoxRecord, cfg *machine.Config) error {
				cfg.BrokerVsockPort = 8787
				return nil
			},
			CopyDisk: func(_ context.Context, _ BoxRecord, src, dst string) error {
				data, err := os.ReadFile(src)
				if err != nil {
					return err
				}
				return os.WriteFile(dst, data, 0o600)
			},
			Boot: func(_ context.Context, record BoxRecord) error {
				running[record.Name] = true
				booted = append(booted, record.Name)
				return nil
			},
			Stop: func(_ context.Context, name string) error {
				running[name] = false
				stopped = append(stopped, name)
				return nil
			},
		},
	})

	seedOCILayout(t, core.ImageStore(), "prison/box:v1", "a")

	ctx := context.Background()
	if err := core.Create(ctx, isolator.CreateSpec{
		Name:    "demo",
		Image:   "prison/box:v1",
		Network: "prison",
		Memory:  "512M",
	}); err != nil {
		t.Fatalf("Create = %v", err)
	}
	if len(booted) != 1 || booted[0] != "demo" {
		t.Fatalf("booted = %v, want [demo]", booted)
	}

	if err := core.Create(ctx, isolator.CreateSpec{
		Name:    "demo",
		Image:   "prison/box:v1",
		Network: "prison",
	}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate Create = %v, want already exists error", err)
	}

	info, err := core.Box(ctx, "demo")
	if err != nil {
		t.Fatalf("Box = %v", err)
	}
	if !info.Exists || !info.Running || info.Transport.Kind != isolator.TransportVsock ||
		info.Transport.Address != "/tmp/demo.sock" {
		t.Fatalf("Box = %+v", info)
	}

	boxes, err := core.ListBoxes(ctx)
	if err != nil || len(boxes) != 1 || boxes[0].Name != "demo" {
		t.Fatalf("ListBoxes = %+v, %v", boxes, err)
	}

	writeFile(t, core.LogPath("demo"), "line-1\nline-2\n")
	var logs bytes.Buffer
	if err := core.Logs(ctx, "demo", &logs); err != nil || logs.String() != "line-1\nline-2\n" {
		t.Fatalf("Logs = %q, %v", logs.String(), err)
	}

	if err := core.Stop(ctx, "demo"); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	info, _ = core.Box(ctx, "demo")
	if info.Running || info.Transport.Ready() {
		t.Fatalf("Box after Stop = %+v, want stopped with empty transport", info)
	}
	if _, err := core.Exec(ctx, isolator.ExecSpec{Box: "demo"}); err == nil ||
		!strings.Contains(err.Error(), "not running") {
		t.Fatalf("Exec(stopped) = %v, want not running error", err)
	}

	if err := core.Start(ctx, "demo"); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if len(booted) != 2 {
		t.Fatalf("booted count = %d, want 2", len(booted))
	}

	if err := core.Delete(ctx, "demo"); err != nil {
		t.Fatalf("Delete = %v", err)
	}
	if len(stopped) != 2 {
		t.Fatalf("stopped count = %d, want 2", len(stopped))
	}
	if info, err := core.Box(ctx, "demo"); err != nil || info.Exists {
		t.Fatalf("Box after Delete = %+v, %v, want absent", info, err)
	}
}

func TestCoreCreateCleansUpOnWriteFailure(t *testing.T) {
	stateDir := t.TempDir()
	core := New(Options[BoxRecord]{
		DriverName:     "test-vm",
		StateDirectory: stateDir,
		Hooks: Hooks[BoxRecord]{
			IsRunning: func(string) bool { return false },
			EnsureDisk: func(_ context.Context, _ string, _ io.Writer) (string, error) {
				return filepath.Join(stateDir, "disk.ext4"), nil
			},
			PrepareRecord: func(base BoxRecord) (BoxRecord, error) {
				return base, nil
			},
			CopyDisk: func(_ context.Context, _ BoxRecord, _, _ string) error {
				return errors.New("copy failed")
			},
			Boot: func(_ context.Context, _ BoxRecord) error { return nil },
			Stop: func(_ context.Context, _ string) error { return nil },
		},
	})
	seedOCILayout(t, core.ImageStore(), "prison/box:v1", "a")

	err := core.Create(context.Background(), isolator.CreateSpec{
		Name:    "broken",
		Image:   "prison/box:v1",
		Network: "prison",
	})
	if err == nil || !strings.Contains(err.Error(), "copy failed") {
		t.Fatalf("Create = %v, want copy failed", err)
	}
	if PathExists(core.BoxDirectory("broken")) {
		t.Errorf("box directory %s still exists after failed Create", core.BoxDirectory("broken"))
	}
}

func TestCoreEnsureDiskSerializesConcurrentPack(t *testing.T) {
	stateDir := t.TempDir()
	core := New(Options[BoxRecord]{
		DriverName:     "test-vm",
		StateDirectory: stateDir,
	})
	seedOCILayout(t, core.ImageStore(), "prison/box:pack", "b")

	var packCalls atomic.Int32
	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := core.EnsureDisk(context.Background(), "prison/box:pack", func(workDir string) (string, error) {
				packCalls.Add(1)
				time.Sleep(30 * time.Millisecond)
				out := filepath.Join(workDir, BoxDiskFile)
				if err := os.WriteFile(out, []byte("ext4"), 0o600); err != nil {
					return "", err
				}
				return out, nil
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("EnsureDisk error = %v", err)
		}
	}
	if got := packCalls.Load(); got != 1 {
		t.Fatalf("pack calls = %d, want 1", got)
	}

	if _, err := core.EnsureDisk(context.Background(), "prison/box:missing", func(string) (string, error) {
		return "", nil
	}); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("EnsureDisk(missing) = %v, want missing image error", err)
	}

	// Plant decoy disks so unvalidated "." or ".." tags hit the fast stat path.
	for _, decoy := range []string{
		filepath.Join(core.StateDirectory(), BoxDiskFile),
		filepath.Join(core.ImagesDirectory(), BoxDiskFile),
	} {
		if err := os.MkdirAll(filepath.Dir(decoy), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(decoy, []byte("decoy"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"", ".", "..", ".locks"} {
		if _, err := core.EnsureDisk(context.Background(), bad, func(string) (string, error) {
			return "", nil
		}); err == nil {
			t.Errorf("EnsureDisk(%q) = nil error, want rejection", bad)
		}
		if _, _, err := core.CreateBuildWorkDir(bad); err == nil {
			t.Errorf("CreateBuildWorkDir(%q) = nil error, want rejection", bad)
		}
	}
}

func TestBuildctlArgsHostAndGuestPaths(t *testing.T) {
	store := ocilayout.Store{Root: filepath.Join(t.TempDir(), "images")}
	seedOCILayout(t, store, "prison/base:aaa", "d")

	hostArgs, err := BuildctlArgs(isolator.BuildSpec{
		Tag:        "prison/box:bbb",
		Dockerfile: "sub/Dockerfile",
		Args:       map[string]string{"Z": "1", "PRISON_BASE": "prison/base:aaa"},
	}, BuildctlOptions{
		Address:    "unix:///run/buildkit/buildkitd.sock",
		ContextDir: "/tmp/ctx",
		LayoutDest: "/tmp/out/oci",
		Store:      store,
		CacheArgs: func(dockerfilePath string, sortedArgNames, namedContexts []string) []string {
			if dockerfilePath != filepath.Join("/tmp/ctx", "sub/Dockerfile") {
				t.Errorf("dockerfilePath = %q", dockerfilePath)
			}
			if strings.Join(sortedArgNames, ",") != "PRISON_BASE,Z" {
				t.Errorf("sortedArgNames = %v", sortedArgNames)
			}
			if len(namedContexts) == 0 {
				t.Error("expected named contexts")
			}
			return []string{"--import-cache", "type=local,src=/cache"}
		},
	})
	if err != nil {
		t.Fatalf("BuildctlArgs(host) = %v", err)
	}
	joinedHost := strings.Join(hostArgs, " ")
	for _, want := range []string{
		"--local dockerfile=/tmp/ctx/sub --opt filename=Dockerfile",
		"--import-cache type=local,src=/cache",
		"--opt build-arg:PRISON_BASE=prison/base:aaa --opt build-arg:Z=1",
		"--oci-layout image1=" + store.LayoutPath("prison/base:aaa"),
		"dest=/tmp/out/oci,name=prison/box:bbb",
	} {
		if !strings.Contains(joinedHost, want) {
			t.Errorf("host args = %q, want %q", joinedHost, want)
		}
	}

	guestArgs, err := BuildctlArgs(isolator.BuildSpec{
		Tag:        "prison/box:bbb",
		Dockerfile: "sub/Dockerfile",
		Args:       map[string]string{"PRISON_BASE": "prison/base:aaa"},
		NoCache:    true,
	}, BuildctlOptions{
		Address:       "unix:///run/buildkit/buildkitd.sock",
		ContextDir:    "/mnt/staging/job-1/context/",
		LayoutDest:    "/mnt/images/prison_box_bbb/oci.partial",
		UseSlashPaths: true,
		Store:         store,
		LayoutPathFor: func(tag string) string {
			return "/mnt/images/" + ocilayout.EscapeTag(tag) + "/oci"
		},
	})
	if err != nil {
		t.Fatalf("BuildctlArgs(guest) = %v", err)
	}
	joinedGuest := strings.Join(guestArgs, " ")
	for _, want := range []string{
		"--no-cache",
		"--local dockerfile=/mnt/staging/job-1/context/sub --opt filename=Dockerfile",
		"--oci-layout image1=/mnt/images/prison_base_aaa/oci",
		"dest=/mnt/images/prison_box_bbb/oci.partial,name=prison/box:bbb",
	} {
		if !strings.Contains(joinedGuest, want) {
			t.Errorf("guest args = %q, want %q", joinedGuest, want)
		}
	}

	for _, bad := range []string{"..", "../Dockerfile", "sub/../../Dockerfile", "/etc/Dockerfile"} {
		for _, useSlash := range []bool{false, true} {
			if _, err := BuildctlArgs(isolator.BuildSpec{
				Tag:        "prison/box:bbb",
				Dockerfile: bad,
			}, BuildctlOptions{
				Address:       "unix:///run/buildkit/buildkitd.sock",
				ContextDir:    "/tmp/ctx",
				LayoutDest:    "/tmp/out/oci",
				UseSlashPaths: useSlash,
				Store:         store,
			}); err == nil {
				t.Errorf("BuildctlArgs(dockerfile=%q, slash=%v) = nil, want error", bad, useSlash)
			}
		}
	}
}

func TestUnpackEmbeddedKernel(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write([]byte("kernel-bytes")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	targetFor := func(digest string) (string, error) {
		return filepath.Join(dir, "kernel-"+digest[:12], "Image"), nil
	}

	if got, found, err := UnpackEmbeddedKernel(nil, "linux.gz", targetFor, 0o700, 0o644); err != nil || found || got != "" {
		t.Fatalf("UnpackEmbeddedKernel(nil) = %q, %v, %v", got, found, err)
	}

	kernelFS := fstest.MapFS{"linux.gz": {Data: compressed.Bytes()}}
	got, found, err := UnpackEmbeddedKernel(kernelFS, "linux.gz", targetFor, 0o700, 0o644)
	if err != nil || !found {
		t.Fatalf("UnpackEmbeddedKernel = %q, %v, %v", got, found, err)
	}
	raw, err := os.ReadFile(got)
	if err != nil || string(raw) != "kernel-bytes" {
		t.Fatalf("unpacked = %q, %v", raw, err)
	}
}

func TestOpenConsoleLogUsesAppend(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "console.log")
	first, err := OpenConsoleLog(logPath)
	if err != nil {
		t.Fatalf("OpenConsoleLog = %v", err)
	}
	defer first.Close()

	if _, err := first.WriteString("guest-boot\n"); err != nil {
		t.Fatal(err)
	}
	second, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if _, err := second.WriteString("serial-line\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := first.WriteString("helper-stderr\n"); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "guest-boot\nserial-line\nhelper-stderr\n"
	if string(got) != want {
		t.Fatalf("console.log = %q, want %q", string(got), want)
	}
}

func TestCoreRequiresStateDirectoryAndGuardsNilIsRunning(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)

	core := New(Options[BoxRecord]{DriverName: "test-vm"})
	ctx := context.Background()

	if err := core.Stop(ctx, "demo"); err == nil {
		t.Fatal("Stop with empty state dir = nil, want error")
	}
	if err := core.Logs(ctx, "demo", io.Discard); err == nil {
		t.Fatal("Logs with empty state dir = nil, want error")
	}
	if _, err := core.Exec(ctx, isolator.ExecSpec{Box: "demo"}); err == nil {
		t.Fatal("Exec with empty state dir = nil, want error")
	}
	if _, _, err := core.CreateBuildWorkDir("prison/box:v1"); err == nil {
		t.Fatal("CreateBuildWorkDir with empty state dir = nil, want error")
	}
	if _, err := core.EnsureDisk(ctx, "prison/box:v1", func(string) (string, error) {
		t.Fatal("pack callback ran with empty state dir")
		return "", nil
	}); err == nil {
		t.Fatal("EnsureDisk with empty state dir = nil, want error")
	}
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("empty state dir created files in cwd: %v", entries)
	}

	withState := New(Options[BoxRecord]{
		DriverName:     "test-vm",
		StateDirectory: t.TempDir(),
	})
	writeFile(t, filepath.Join(withState.BoxDirectory("demo"), BoxRecordFile),
		`{"name":"demo","network":"prison","image":"prison/box:v1"}`)
	info, err := withState.Box(ctx, "demo")
	if err != nil || !info.Exists || info.Running {
		t.Fatalf("Box with nil IsRunning = %+v, %v", info, err)
	}
}

func TestWaitForAgentAndWaitForExit(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "console.log")
	writeFile(t, logPath, "panic: boot failed\n")

	exited := make(chan struct{})
	close(exited)
	err := WaitForAgent(
		context.Background(), "box demo", filepath.Join(t.TempDir(), "missing.sock"),
		logPath, exited, time.Second, 10*time.Millisecond,
	)
	if err == nil || !strings.Contains(err.Error(), "box demo stopped during startup") ||
		!strings.Contains(err.Error(), "panic: boot failed") {
		t.Fatalf("WaitForAgent(exited) = %v", err)
	}

	neverExited := make(chan struct{})
	timeoutErr := WaitForAgent(
		context.Background(), "image builder", filepath.Join(t.TempDir(), "missing.sock"),
		logPath, neverExited, 20*time.Millisecond, 5*time.Millisecond,
	)
	if timeoutErr == nil ||
		!strings.Contains(timeoutErr.Error(), "image builder did not start within") ||
		strings.Contains(timeoutErr.Error(), "box image builder") {
		t.Fatalf("WaitForAgent(timeout) = %v", timeoutErr)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if WaitForExit(canceled, time.Second, func() bool { return true }) {
		t.Fatal("WaitForExit(canceled) = true, want false")
	}

	checks := 0
	if !WaitForExit(context.Background(), time.Second, func() bool {
		checks++
		return checks < 2
	}) {
		t.Fatal("WaitForExit(exiting) = false, want true")
	}
}

func TestSpawnDetachedAndStopProcess(t *testing.T) {
	if err := StopProcess(context.Background(), StopProcessOptions{
		Label: "box idle",
		PID:   0,
		Alive: func() bool { return true },
	}); err != nil {
		t.Fatalf("StopProcess(PID=0) = %v, want nil", err)
	}

	dir := t.TempDir()
	console, err := OpenConsoleLog(filepath.Join(dir, ConsoleLogFile))
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close()

	pidPath := filepath.Join(dir, "vm.pid")
	exited, terminate, err := SpawnDetached(
		exec.Command("sleep", "60"), pidPath, console, time.Second,
	)
	if err != nil {
		t.Fatalf("SpawnDetached = %v", err)
	}
	rawPID, err := os.ReadFile(pidPath)
	if err != nil {
		terminate()
		t.Fatalf("ReadFile(pidPath) = %v", err)
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID))); err != nil || pid <= 0 {
		terminate()
		t.Fatalf("pid file = %q, %v", string(rawPID), err)
	}
	terminate()
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("process did not exit after terminate")
	}
	if PathExists(pidPath) {
		t.Fatalf("pid file %s still exists after terminate", pidPath)
	}

	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start sleep = %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := StopProcess(canceled, StopProcessOptions{
		Label: "box sleeper",
		PID:   cmd.Process.Pid,
		Alive: func() bool {
			select {
			case <-done:
				return false
			default:
				return true
			}
		},
	}); err != nil {
		t.Fatalf("StopProcess(canceled) = %v, want nil", err)
	}
}

func TestCaptureCommand(t *testing.T) {
	runner := func(_ context.Context, cmd Command) (int, error) {
		_, _ = io.WriteString(cmd.Stdout, "ok:"+strings.Join(cmd.Arguments, ","))
		_, _ = io.WriteString(cmd.Stderr, "warn")
		return 3, nil
	}
	stdout, stderr, status, err := CaptureCommand(context.Background(), runner, "tool", "a", "b")
	if err != nil || status != 3 || stdout != "ok:a,b" || stderr != "warn" {
		t.Fatalf("CaptureCommand = %q, %q, %d, %v", stdout, stderr, status, err)
	}
}

func TestStopProcessHonorsTermGraceAfterCancel(t *testing.T) {
	dir := t.TempDir()
	readyPath := filepath.Join(dir, "ready")
	cleanPath := filepath.Join(dir, "clean")

	script := `trap 'kill "$pid" 2>/dev/null || true; sleep 0.2; printf clean > "$2"; exit 0' TERM
sleep 60 &
pid=$!
printf ready > "$1"
wait "$pid"
`
	cmd := exec.Command("/bin/sh", "-c", script, "term-grace", readyPath, cleanPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start sh = %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
	})

	readyDeadline := time.Now().Add(2 * time.Second)
	for !PathExists(readyPath) {
		if time.Now().After(readyDeadline) {
			t.Fatal("child shell did not signal readiness")
		}
		time.Sleep(10 * time.Millisecond)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	err := StopProcess(canceled, StopProcessOptions{
		Label:     "box graceful",
		PID:       cmd.Process.Pid,
		TermGrace: 2 * time.Second,
		Alive: func() bool {
			select {
			case <-done:
				return false
			default:
				return true
			}
		},
	})
	if err != nil {
		t.Fatalf("StopProcess(canceled, TermGrace) = %v, want nil", err)
	}
	got, err := os.ReadFile(cleanPath)
	if err != nil || string(got) != "clean" {
		t.Fatalf("clean marker = %q, %v, want clean (process was killed before TermGrace)", got, err)
	}
}

func TestCoreDeleteAndStartSerializeUnderBoxesLock(t *testing.T) {
	stateDir := t.TempDir()
	writeFile(t, filepath.Join(stateDir, "boxes", "demo", BoxRecordFile),
		`{"name":"demo","image":"prison/box:v1","network":"prison"}`)

	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	var bootCalls atomic.Int32
	var running atomic.Bool

	core := New(Options[BoxRecord]{
		DriverName:     "test-vm",
		StateDirectory: stateDir,
		Hooks: Hooks[BoxRecord]{
			IsRunning: func(string) bool { return running.Load() },
			Boot: func(_ context.Context, _ BoxRecord) error {
				bootCalls.Add(1)
				time.Sleep(50 * time.Millisecond)
				running.Store(true)
				return nil
			},
			Stop: func(_ context.Context, _ string) error {
				close(stopEntered)
				<-releaseStop
				running.Store(false)
				return nil
			},
		},
	})

	// Concurrent Start calls serialize and boot only once.
	var startWG sync.WaitGroup
	startErrs := make(chan error, 2)
	for range 2 {
		startWG.Add(1)
		go func() {
			defer startWG.Done()
			startErrs <- core.Start(context.Background(), "demo")
		}()
	}
	startWG.Wait()
	close(startErrs)
	for err := range startErrs {
		if err != nil {
			t.Fatalf("concurrent Start = %v", err)
		}
	}
	if got := bootCalls.Load(); got != 1 {
		t.Fatalf("bootCalls = %d, want 1", got)
	}

	// Delete holds lockBoxes across Stop so Start cannot boot mid-delete.
	running.Store(false)
	deleteDone := make(chan error, 1)
	go func() {
		deleteDone <- core.Delete(context.Background(), "demo")
	}()
	<-stopEntered

	startDone := make(chan error, 1)
	go func() {
		startDone <- core.Start(context.Background(), "demo")
	}()
	select {
	case err := <-startDone:
		close(releaseStop)
		t.Fatalf("Start returned while Delete held lock inside Stop: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	close(releaseStop)
	if err := <-deleteDone; err != nil {
		t.Fatalf("Delete = %v", err)
	}
	if err := <-startDone; err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("Start after Delete = %v, want does not exist error", err)
	}
	if got := bootCalls.Load(); got != 1 {
		t.Fatalf("bootCalls after blocked Start = %d, want 1", got)
	}
}

func TestCorePerBoxLockSerializesStopAndAllowsOtherBoxes(t *testing.T) {
	stateDir := t.TempDir()
	writeFile(t, filepath.Join(stateDir, "boxes", "alpha", BoxRecordFile),
		`{"name":"alpha","image":"prison/box:v1","network":"prison"}`)
	writeFile(t, filepath.Join(stateDir, "boxes", "beta", BoxRecordFile),
		`{"name":"beta","image":"prison/box:v1","network":"prison"}`)

	alphaBootEntered := make(chan struct{})
	releaseAlphaBoot := make(chan struct{})
	var alphaStopped atomic.Bool
	var betaBooted atomic.Bool

	core := New(Options[BoxRecord]{
		DriverName:     "test-vm",
		StateDirectory: stateDir,
		Hooks: Hooks[BoxRecord]{
			IsRunning: func(string) bool { return false },
			Boot: func(_ context.Context, record BoxRecord) error {
				if record.Name == "alpha" {
					close(alphaBootEntered)
					<-releaseAlphaBoot
					return nil
				}
				betaBooted.Store(true)
				return nil
			},
			Stop: func(_ context.Context, name string) error {
				if name == "alpha" {
					alphaStopped.Store(true)
				}
				return nil
			},
		},
	})

	alphaDone := make(chan error, 1)
	go func() {
		alphaDone <- core.Start(context.Background(), "alpha")
	}()
	<-alphaBootEntered

	// An unrelated box can start while alpha is booting.
	if err := core.Start(context.Background(), "beta"); err != nil {
		close(releaseAlphaBoot)
		t.Fatalf("Start(beta) while alpha booting = %v", err)
	}
	if !betaBooted.Load() {
		close(releaseAlphaBoot)
		t.Fatal("beta Boot did not run while alpha was booting")
	}

	// Stop on alpha respects ctx cancellation while alpha's lock is held.
	cancelCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if err := core.Stop(cancelCtx, "alpha"); !errors.Is(err, context.DeadlineExceeded) {
		close(releaseAlphaBoot)
		t.Fatalf("Stop(alpha) with timeout = %v, want context.DeadlineExceeded", err)
	}
	if alphaStopped.Load() {
		close(releaseAlphaBoot)
		t.Fatal("alpha Stop ran while alpha Boot held per-box lock")
	}

	// Uncanceled Stop on alpha blocks until Start(alpha) finishes, then runs.
	stopDone := make(chan error, 1)
	go func() {
		stopDone <- core.Stop(context.Background(), "alpha")
	}()
	select {
	case err := <-stopDone:
		close(releaseAlphaBoot)
		t.Fatalf("Stop(alpha) returned while alpha Boot held lock: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	close(releaseAlphaBoot)
	if err := <-alphaDone; err != nil {
		t.Fatalf("Start(alpha) = %v", err)
	}
	if err := <-stopDone; err != nil {
		t.Fatalf("Stop(alpha) = %v", err)
	}
	if !alphaStopped.Load() {
		t.Fatal("alpha Stop did not run after Start(alpha) finished")
	}
}
