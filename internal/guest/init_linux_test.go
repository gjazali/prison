//go:build linux

package guest

import (
	"bufio"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/guest/procrun"
	"prison/internal/machine"
)

func TestWaitChildLoopNormalExit(t *testing.T) {
	signals := make(chan os.Signal, 16)
	signal.Notify(signals, unix.SIGCHLD)
	defer signal.Stop(signals)

	ready := make(chan struct{})
	close(ready)
	code := waitChildLoop(childSupervisor{
		name: `"exit 7"`,
		start: func() (*exec.Cmd, error) {
			cmd := exec.Command("sh", "-c", "exit 7")
			return cmd, cmd.Start()
		},
		ready:       ready,
		runner:      &procrun.Runner{},
		signals:     signals,
		stopTimeout: time.Second,
		logger:      log.New(io.Discard, "", 0),
	})
	if code != 7 {
		t.Fatalf("waitChildLoop() = %d, want 7", code)
	}
}

func TestWaitChildLoopSignalAndFatalBeforeReady(t *testing.T) {
	logger := log.New(io.Discard, "", 0)

	t.Run("signal before ready", func(t *testing.T) {
		signals := make(chan os.Signal, 1)
		signals <- unix.SIGTERM
		ready := make(chan struct{})
		code := waitChildLoop(childSupervisor{
			name:    "pending",
			ready:   ready,
			runner:  &procrun.Runner{},
			signals: signals,
			logger:  logger,
		})
		if code != 128+int(unix.SIGTERM) {
			t.Fatalf("waitChildLoop(SIGTERM before ready) = %d, want %d",
				code, 128+int(unix.SIGTERM))
		}
	})

	t.Run("fatal before ready", func(t *testing.T) {
		fatal := make(chan error, 1)
		fatal <- errors.New("resolver failed")
		ready := make(chan struct{})
		code := waitChildLoop(childSupervisor{
			name:    "pending",
			ready:   ready,
			fatal:   fatal,
			runner:  &procrun.Runner{},
			signals: make(chan os.Signal, 1),
			logger:  logger,
		})
		if code != 1 {
			t.Fatalf("waitChildLoop(fatal before ready) = %d, want 1", code)
		}
	})
}

func TestWaitChildLoopFatalTerminatesAndForceKillsChild(t *testing.T) {
	signals := make(chan os.Signal, 16)
	signal.Notify(signals, unix.SIGCHLD)
	defer signal.Stop(signals)

	// The child ignores SIGTERM so the loop escalates to SIGKILL.
	cmd := exec.Command("sh", "-c", "trap '' TERM; echo ready; exec sleep 30")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil ||
		strings.TrimSpace(line) != "ready" {
		_ = cmd.Process.Kill()
		t.Fatalf("child startup line = %q, %v, want ready", line, err)
	}
	_ = stdout.Close()

	fatal := make(chan error, 1)
	fatal <- errors.New("tunnel closed")

	started := time.Now()
	code := waitChildLoop(childSupervisor{
		name:        "stubborn",
		child:       cmd,
		fatal:       fatal,
		runner:      &procrun.Runner{},
		signals:     signals,
		stopTimeout: 150 * time.Millisecond,
		logger:      log.New(io.Discard, "", 0),
	})
	if code != 1 {
		t.Fatalf("waitChildLoop(fatal) = %d, want 1", code)
	}
	if time.Since(started) > 5*time.Second {
		t.Fatalf("waitChildLoop took %s, want force kill", time.Since(started))
	}
}

func TestConfigureSudoAt(t *testing.T) {
	runner := &procrun.Runner{}

	t.Run("without visudo on PATH", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		path := filepath.Join(t.TempDir(), "sudoers.d", "prison")

		if err := configureSudoAt(path, runner, false); err != nil {
			t.Fatalf("configureSudoAt(disable missing) = %v, want nil", err)
		}
		if err := configureSudoAt(path, runner, true); err != nil {
			t.Fatalf("configureSudoAt(enable) = %v", err)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(content), "dev ALL=(ALL) NOPASSWD: ALL") {
			t.Fatalf("sudoers content = %q", content)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o440 {
			t.Fatalf("sudoers mode = %o, %v, want 440", info.Mode().Perm(), err)
		}
		if err := configureSudoAt(path, runner, false); err != nil {
			t.Fatalf("configureSudoAt(disable) = %v", err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("sudoers file still exists after disable: %v", err)
		}
	})

	t.Run("with passing visudo", func(t *testing.T) {
		binDir := t.TempDir()
		visudo := filepath.Join(binDir, "visudo")
		if err := os.WriteFile(visudo, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		path := filepath.Join(t.TempDir(), "sudoers.d", "prison")

		if err := configureSudoAt(path, runner, true); err != nil {
			t.Fatalf("configureSudoAt(valid visudo) = %v, want nil", err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("sudoers file missing after valid visudo: %v", err)
		}
	})

	t.Run("with failing visudo removes invalid rule", func(t *testing.T) {
		binDir := t.TempDir()
		visudo := filepath.Join(binDir, "visudo")
		if err := os.WriteFile(visudo, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		path := filepath.Join(t.TempDir(), "sudoers.d", "prison")

		if err := configureSudoAt(path, runner, true); err == nil ||
			!strings.Contains(err.Error(), "not valid") {
			t.Fatalf("configureSudoAt(invalid visudo) = %v, want invalid rule error", err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("invalid sudoers file was not removed: %v", err)
		}
	})
}

func TestInstallShimsAt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".prison", "bin")
	dev := procrun.Identity{UID: os.Getuid(), GID: os.Getgid()}
	if err := installShimsAt(dir, dev); err != nil {
		t.Fatalf("installShimsAt() = %v", err)
	}
	for _, name := range []string{"prison-sign", "prison-ssh-sign"} {
		target, err := os.Readlink(filepath.Join(dir, name))
		if err != nil || target != machine.GuestBinary {
			t.Fatalf("symlink %s = %q, %v, want %q",
				name, target, err, machine.GuestBinary)
		}
	}
	// Re-running replaces existing symlinks without error.
	if err := installShimsAt(dir, dev); err != nil {
		t.Fatalf("installShimsAt(second call) = %v", err)
	}
}

func TestMountReadOnlyValidation(t *testing.T) {
	dir := t.TempDir()
	if err := mountReadOnly(filepath.Join(dir, "missing")); err != nil {
		t.Fatalf("mountReadOnly(missing) = %v, want nil", err)
	}
	if err := mountReadOnly(dir); err == nil ||
		!strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("mountReadOnly(dir) = %v, want regular file error", err)
	}
}
