package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/config"
	"prison/internal/session"
	"prison/internal/ui"
)

func TestReportInmateSessionExitPrintsNoticeOnCleanAndStatusExits(
	t *testing.T,
) {
	t.Parallel()
	want := "==> " + session.InmateExitNotice + "\n"
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "zero exit", err: nil, want: want},
		{
			name: "non-zero exit status",
			err:  &ui.ExitError{Status: 130},
			want: want,
		},
		{
			name: "execution error",
			err:  errors.New("connection lost"),
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var errBuf bytes.Buffer
			session.ReportInmateSessionExit(
				ui.NewConsole(nil, nil, &errBuf), tc.err)
			if errBuf.String() != tc.want {
				t.Errorf("stderr = %q, want %q", errBuf.String(), tc.want)
			}
		})
	}
}

func TestTakeAutoSessionCheckpointRecordsChangesAndRespectsConfig(
	t *testing.T,
) {
	t.Parallel()
	tempRoot := t.TempDir()
	prisonRoot := filepath.Join(tempRoot, "root")
	projectDir := filepath.Join(tempRoot, "project")
	writeTestFile(t, filepath.Join(projectDir, "main.go"), "package main\n")

	var outBuf, errBuf bytes.Buffer
	console := ui.NewConsole(nil, &outBuf, &errBuf)
	harness := newTestCLI(t, testCLIOptions{
		RootDir: prisonRoot,
		WorkDir: projectDir,
	})
	env, err := harness.loadEnvironment(console)
	if err != nil {
		t.Fatalf("loadEnvironment: %v", err)
	}
	current, err := env.OpenCurrent()
	if err != nil {
		t.Fatalf("OpenCurrent: %v", err)
	}

	current.TakeAutoCheckpoint(
		session.AutoCheckpointLabel("before", "claude-code", false))
	if !strings.Contains(errBuf.String(),
		"checkpoint 0001 recorded (auto: before claude-code)") {
		t.Fatalf("first auto checkpoint stderr = %q", errBuf.String())
	}

	// Unchanged tree produces no duplicate checkpoint.
	errBuf.Reset()
	current.TakeAutoCheckpoint(
		session.AutoCheckpointLabel("after", "claude-code", false))
	if errBuf.String() != "" {
		t.Fatalf("unchanged auto checkpoint stderr = %q, want empty",
			errBuf.String())
	}

	// Simulate an edit inside the box, then post-session checkpoint records
	// 0002.
	if err := os.WriteFile(filepath.Join(projectDir, "main.go"),
		[]byte("package main // agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	errBuf.Reset()
	current.TakeAutoCheckpoint(
		session.AutoCheckpointLabel("after", "claude-code", true))
	if !strings.Contains(errBuf.String(),
		"checkpoint 0002 recorded (auto: after claude-code (--yolo))") {
		t.Fatalf("post-edit auto checkpoint stderr = %q", errBuf.String())
	}

	// When `[checkpoint] auto = false`, nothing is recorded even after edits.
	disabled := false
	current.Config = &config.Project{
		Checkpoint: config.ProjectCheckpoint{Auto: &disabled},
	}
	if err := os.WriteFile(filepath.Join(projectDir, "main.go"),
		[]byte("package main // third\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	errBuf.Reset()
	current.TakeAutoCheckpoint(
		session.AutoCheckpointLabel("before", "claude-code", false))
	if errBuf.String() != "" {
		t.Fatalf("disabled auto checkpoint stderr = %q, want empty",
			errBuf.String())
	}

	store, err := current.OpenCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	list, err := store.List()
	if err != nil || len(list) != 2 {
		t.Fatalf("List() = %+v, %v, want 2 checkpoints", list, err)
	}
}
