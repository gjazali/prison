package session

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"prison/internal/checkpoint"
	"prison/internal/state"
	"prison/internal/ui"
)

func TestCheckpointProgressSilentBeforeDelay(t *testing.T) {
	t.Parallel()
	for _, isTTY := range []bool{false, true} {
		var errBuf bytes.Buffer
		console := &ui.Console{
			Err:           &errBuf,
			ErrIsTerminal: func() bool { return isTTY },
		}
		current := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		progress := newCheckpointProgress(
			console, "xterm-256color", time.Second, func() time.Time {
				return current
			})

		current = current.Add(999 * time.Millisecond)
		progress.Update(checkpoint.Progress{
			ScannedFiles: 500,
			TotalBytes:   10 << 20,
		})
		progress.Finish()

		if errBuf.Len() != 0 {
			t.Errorf("isTTY=%v wrote %q before delay, want empty",
				isTTY, errBuf.String())
		}
	}
}

func TestCheckpointProgressTTYUpdatesClearsAndTruncates(t *testing.T) {
	t.Parallel()
	var errBuf bytes.Buffer
	console := &ui.Console{
		Out:           &bytes.Buffer{},
		Err:           &errBuf,
		ErrIsTerminal: func() bool { return true },
		WindowSize:    func() (int, int) { return 24, 80 },
	}
	current := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	progress := newCheckpointProgress(
		console, "xterm-256color", time.Second, func() time.Time {
			return current
		})

	current = current.Add(time.Second)
	progress.Update(checkpoint.Progress{})
	progress.Update(checkpoint.Progress{TotalBytes: 2 << 20})
	progress.Update(checkpoint.Progress{ScannedFiles: 1, TotalBytes: 1 << 20})
	progress.Update(checkpoint.Progress{
		ScannedFiles: 4200,
		TotalBytes:   62 << 20,
	})
	progress.Update(checkpoint.Progress{
		ScannedFiles: 1,
		TotalBytes:   -5,
	})
	progress.Finish()
	progress.Update(checkpoint.Progress{ScannedFiles: 5000, TotalBytes: 70 << 20})
	progress.Finish()

	want := "\r\x1b[K==> recording checkpoint" +
		"\r\x1b[K==> recording checkpoint (2.0M)" +
		"\r\x1b[K==> recording checkpoint (1 file, 1.0M)" +
		"\r\x1b[K==> recording checkpoint (4200 files, 62.0M)" +
		"\r\x1b[K==> recording checkpoint (1 file, 0B)" +
		"\r\x1b[K"
	if got := errBuf.String(); got != want {
		t.Fatalf("TTY progress = %q, want %q", got, want)
	}

	var narrowBuf bytes.Buffer
	narrowConsole := &ui.Console{
		Out:           &bytes.Buffer{},
		Err:           &narrowBuf,
		ErrIsTerminal: func() bool { return true },
		WindowSize:    func() (int, int) { return 24, 30 },
	}
	narrow := newCheckpointProgress(
		narrowConsole, "xterm-256color", 0, func() time.Time {
			return current
		})
	narrow.Update(checkpoint.Progress{
		ScannedFiles: 100000,
		TotalBytes:   1900 << 20,
	})
	rendered := strings.TrimPrefix(narrowBuf.String(), "\r\x1b[K")
	if len(rendered) >= 30 {
		t.Errorf("narrow line len = %d (%q), want < 30",
			len(rendered), rendered)
	}

	var oneColBuf bytes.Buffer
	oneColConsole := &ui.Console{
		Err:           &oneColBuf,
		ErrIsTerminal: func() bool { return true },
		WindowSize:    func() (int, int) { return 24, 1 },
	}
	oneCol := newCheckpointProgress(
		oneColConsole, "xterm-256color", 0, func() time.Time {
			return current
		})
	oneCol.Update(checkpoint.Progress{ScannedFiles: 10, TotalBytes: 1024})
	oneCol.Finish()
	if oneColBuf.Len() != 0 {
		t.Errorf("1-column terminal wrote %q, want empty", oneColBuf.String())
	}
}

func TestCheckpointProgressNonTTYAndDumbTermPrintOnceWithoutEscapes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		isTTY bool
		term  string
	}{
		{name: "non-tty", isTTY: false, term: "xterm-256color"},
		{name: "dumb-term", isTTY: true, term: "dumb"},
		{name: "dumb-term-upper", isTTY: true, term: "DUMB"},
	}
	for _, tc := range cases {
		var errBuf bytes.Buffer
		console := &ui.Console{
			Err:           &errBuf,
			ErrIsTerminal: func() bool { return tc.isTTY },
		}
		current := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		progress := newCheckpointProgress(
			console, tc.term, time.Second, func() time.Time {
				return current
			})

		current = current.Add(time.Second)
		progress.Update(checkpoint.Progress{ScannedFiles: 100, TotalBytes: 4 << 20})
		current = current.Add(200 * time.Millisecond)
		progress.Update(checkpoint.Progress{ScannedFiles: 500, TotalBytes: 20 << 20})
		progress.Finish()

		want := "==> recording checkpoint\n"
		if got := errBuf.String(); got != want {
			t.Errorf("%s progress = %q, want %q", tc.name, got, want)
		}
	}
}

func TestCheckpointProgressHandlesNilReceiversAndDumbSessionEnv(t *testing.T) {
	t.Parallel()
	var nilProgress *CheckpointProgress
	nilProgress.Update(checkpoint.Progress{ScannedFiles: 1, TotalBytes: 10})
	nilProgress.Finish()

	noConsole := NewCheckpointProgress(nil)
	noConsole.Update(checkpoint.Progress{ScannedFiles: 1, TotalBytes: 10})
	noConsole.Finish()

	var nilSession *Session
	if nilSession.NewCheckpointProgress() == nil {
		t.Fatal("nilSession.NewCheckpointProgress() = nil")
	}

	var errBuf bytes.Buffer
	sess := &Session{
		Environment: &Environment{
			IO: &ui.Console{
				Err:           &errBuf,
				ErrIsTerminal: func() bool { return true },
			},
			LookupEnv: func(name string) (string, bool) {
				if name == "TERM" {
					return "dumb", true
				}
				return "", false
			},
		},
	}
	progress := sess.NewCheckpointProgress()
	progress.delay = 0
	progress.Update(checkpoint.Progress{ScannedFiles: 10, TotalBytes: 2048})
	progress.Finish()
	if got := errBuf.String(); got != "==> recording checkpoint\n" {
		t.Fatalf("dumb session progress = %q, want plain line", got)
	}
}

func TestTakeAutoCheckpointSuccessAndErrorPaths(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	root, err := state.OpenRoot(filepath.Join(tempDir, "root"))
	if err != nil {
		t.Fatal(err)
	}
	projectDir := filepath.Join(tempDir, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(projectDir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}

	var errBuf bytes.Buffer
	sess := &Session{
		Environment: &Environment{
			Root: root,
			IO: &ui.Console{
				Out:           &bytes.Buffer{},
				Err:           &errBuf,
				ErrIsTerminal: func() bool { return true },
			},
		},
		Project:   project,
		Directory: projectDir,
	}
	sess.TakeAutoCheckpoint("auto: before test")
	if !strings.Contains(errBuf.String(),
		"==> checkpoint 0001 recorded (auto: before test)\n") {
		t.Fatalf("TakeAutoCheckpoint stderr = %q", errBuf.String())
	}

	errBuf.Reset()
	sess.Directory = filepath.Join(tempDir, "missing-dir")
	sess.TakeAutoCheckpoint("auto: missing")
	if !strings.Contains(errBuf.String(), "warn: skipping automatic checkpoint:") {
		t.Fatalf("TakeAutoCheckpoint(missing) stderr = %q", errBuf.String())
	}
}
