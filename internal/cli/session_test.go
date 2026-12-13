package cli

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/config"
	"prison/internal/ui"
)

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	original := os.Stderr
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = writer
	defer func() {
		os.Stderr = original
	}()

	fn()

	if err := writer.Close(); err != nil {
		t.Fatalf("close stderr writer: %v", err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read stderr: %v", err)
	}
	_ = reader.Close()
	return string(data)
}

func TestReportInmateSessionExitPrintsNoticeOnCleanAndStatusExits(t *testing.T) {
	want := "==> " + inmateExitNotice + "\n"
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "zero exit", err: nil, want: want},
		{name: "non-zero exit status", err: &ui.ExitError{Status: 130}, want: want},
		{name: "execution error", err: errors.New("connection lost"), want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := captureStderr(t, func() {
				reportInmateSessionExit(tc.err)
			})
			if got != tc.want {
				t.Errorf("stderr = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTakeAutoSessionCheckpointRecordsChangesAndRespectsConfig(t *testing.T) {
	tempRoot := t.TempDir()
	prisonRoot := filepath.Join(tempRoot, "root")
	projectDir := filepath.Join(tempRoot, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRISON_ROOT", prisonRoot)
	t.Chdir(projectDir)

	current, err := openSession()
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}

	stderr := captureStderr(t, func() {
		takeAutoSessionCheckpoint(current, inmateSessionCheckpointLabel("before", "claude-code", false))
	})
	if !strings.Contains(stderr, "checkpoint 0001 recorded (auto: before claude-code)") {
		t.Fatalf("first auto checkpoint stderr = %q", stderr)
	}

	// Unchanged tree produces no duplicate checkpoint.
	stderr = captureStderr(t, func() {
		takeAutoSessionCheckpoint(current, inmateSessionCheckpointLabel("after", "claude-code", false))
	})
	if stderr != "" {
		t.Fatalf("unchanged auto checkpoint stderr = %q, want empty", stderr)
	}

	// Simulate an edit inside the box, then post-session checkpoint records 0002.
	if err := os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("package main // agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr = captureStderr(t, func() {
		takeAutoSessionCheckpoint(current, inmateSessionCheckpointLabel("after", "claude-code", true))
	})
	if !strings.Contains(stderr, "checkpoint 0002 recorded (auto: after claude-code (--yolo))") {
		t.Fatalf("post-edit auto checkpoint stderr = %q", stderr)
	}

	// When `[checkpoint] auto = false`, nothing is recorded even after edits.
	disabled := false
	current.Config = &config.Project{
		Checkpoint: config.ProjectCheckpoint{Auto: &disabled},
	}
	if err := os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("package main // third\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr = captureStderr(t, func() {
		takeAutoSessionCheckpoint(current, inmateSessionCheckpointLabel("before", "claude-code", false))
	})
	if stderr != "" {
		t.Fatalf("disabled auto checkpoint stderr = %q, want empty", stderr)
	}

	store, err := openCheckpointStore(current)
	if err != nil {
		t.Fatal(err)
	}
	list, err := store.List()
	if err != nil || len(list) != 2 {
		t.Fatalf("List() = %+v, %v, want 2 checkpoints", list, err)
	}
}
