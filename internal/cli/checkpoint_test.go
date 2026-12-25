package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"prison/internal/ui"
)

func captureStdoutAndStderr(t *testing.T, fn func() error) (string, string, error) {
	t.Helper()
	origStdout, origStderr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe stdout: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe stderr: %v", err)
	}
	os.Stdout = outW
	os.Stderr = errW
	defer func() {
		os.Stdout = origStdout
		os.Stderr = origStderr
	}()

	runErr := fn()

	_ = outW.Close()
	_ = errW.Close()
	outBytes, _ := io.ReadAll(outR)
	errBytes, _ := io.ReadAll(errR)
	_ = outR.Close()
	_ = errR.Close()
	return string(outBytes), string(errBytes), runErr
}

func execCheckpointCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	return captureStdoutAndStderr(t, func() error {
		root := newRootCommand()
		root.SetArgs(append([]string{"checkpoint"}, args...))
		return root.Execute()
	})
}

func TestCheckpointCLIDedupGitignoreDiffBetweenPathRestoreAndStepGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	tempRoot := t.TempDir()
	prisonRoot := filepath.Join(tempRoot, "prison-root")
	projectDir := filepath.Join(tempRoot, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRISON_ROOT", prisonRoot)
	t.Setenv("PRISON_PAGER", "")
	t.Setenv("PRISON_DIFF_TOOL", "")
	t.Chdir(projectDir)

	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", projectDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	gitRun("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(projectDir, ".gitignore"), []byte("build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projectDir, "build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "build", "ignored.bin"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projectDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "src", "app.go"), []byte("package main // v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "notes.txt"), []byte("n1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", ".")
	gitRun("commit", "-m", "v1")

	// Take initial checkpoint: .gitignore excludes build/ignored.bin -> 4 entries (.gitignore, notes.txt, src, src/app.go).
	out, _, err := execCheckpointCLI(t)
	if err != nil {
		t.Fatalf("checkpoint take 1: %v", err)
	}
	if !strings.Contains(out, "checkpoint 0001 recorded, 4 entries") {
		t.Fatalf("unexpected take output: %q", out)
	}

	// Running bare `prison checkpoint` again with no changes skips duplicate.
	out, _, err = execCheckpointCLI(t)
	if err != nil {
		t.Fatalf("checkpoint duplicate: %v", err)
	}
	if !strings.Contains(out, "no changes since checkpoint 0001") {
		t.Fatalf("expected no-op message, got %q", out)
	}

	// `--allow-empty` forces a snapshot when explicitly requested.
	out, _, err = execCheckpointCLI(t, "take", "--allow-empty", "forced")
	if err != nil || !strings.Contains(out, "checkpoint 0002 recorded") {
		t.Fatalf("checkpoint take --allow-empty: %q, %v", out, err)
	}

	// Edit files, commit v2, take checkpoint 0003.
	if err := os.WriteFile(filepath.Join(projectDir, "src", "app.go"), []byte("package main // v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "notes.txt"), []byte("n2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", ".")
	gitRun("commit", "-m", "v2")

	out, _, err = execCheckpointCLI(t, "take", "v2")
	if err != nil || !strings.Contains(out, "checkpoint 0003 recorded") {
		t.Fatalf("checkpoint take v2: %q, %v", out, err)
	}

	//Checkpoint-to-checkpoint diff filtered to src/app.go exits 1 (has changes) and excludes notes.txt.
	out, _, err = execCheckpointCLI(t, "diff", "1", "3", "--", "src/app.go")
	var exitErr *ui.ExitError
	if !errors.As(err, &exitErr) || exitErr.Status != 1 {
		t.Fatalf("diff 1 3 exit = %v, want status 1", err)
	}
	if !strings.Contains(out, "between checkpoint 0001 and checkpoint 0003") ||
		!strings.Contains(out, "src/app.go") ||
		strings.Contains(out, "notes.txt") {
		t.Fatalf("unexpected filtered diff output:\n%s", out)
	}

	// Step back with `--git` rolls back both working tree and HEAD to v1.
	_, _, err = execCheckpointCLI(t, "back") // 0003 -> 0002 (which was at v1)
	if err != nil {
		t.Fatalf("back without --git: %v", err)
	}
	// Restore forward to 0003 then `back --git` to 0002 to verify git rollback on step.
	_, _, err = execCheckpointCLI(t, "forward")
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	out, _, err = execCheckpointCLI(t, "back", "--git")
	if err != nil {
		t.Fatalf("back --git: %v", err)
	}
	if !strings.Contains(out, "restored git state") {
		t.Fatalf("back --git output missing git restore:\n%s", out)
	}

	// Restore forward with --git back to 0003, then restore ONLY src/app.go from 0001.
	if _, _, err := execCheckpointCLI(t, "forward", "--git"); err != nil {
		t.Fatalf("forward --git: %v", err)
	}
	_, _, err = execCheckpointCLI(t, "restore", "1", "src/app.go")
	if err != nil {
		t.Fatalf("restore 1 src/app.go: %v", err)
	}
	appData, _ := os.ReadFile(filepath.Join(projectDir, "src", "app.go"))
	notesData, _ := os.ReadFile(filepath.Join(projectDir, "notes.txt"))
	if string(appData) != "package main // v1\n" || string(notesData) != "n2\n" {
		t.Fatalf("after path restore: app=%q, notes=%q", appData, notesData)
	}

	// Live diff output includes the CLI hint to save changes.
	out, _, err = execCheckpointCLI(t, "diff")
	if !errors.As(err, &exitErr) || exitErr.Status != 1 {
		t.Fatalf("live diff exit = %v, want status 1", err)
	}
	wantHint := "Run `prison checkpoint` to save these changes."
	if !strings.Contains(out, wantHint) {
		t.Fatalf("live diff missing CLI save hint:\n%s", out)
	}
}

func TestParseDiffArgumentsForms(t *testing.T) {
	storeDir := t.TempDir()
	projectDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projectDir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRISON_ROOT", storeDir)
	t.Chdir(projectDir)

	_, store, err := openCheckpointSession()
	if err != nil {
		t.Fatalf("openCheckpointSession: %v", err)
	}

	cases := []struct {
		args      []string
		dash      int
		wantFrom  string
		wantTo    string
		wantPaths []string
	}{
		{args: nil, dash: -1, wantFrom: "", wantTo: "", wantPaths: nil},
		{args: []string{"1"}, dash: -1, wantFrom: "1", wantTo: "", wantPaths: nil},
		{args: []string{"1", "2"}, dash: -1, wantFrom: "1", wantTo: "2", wantPaths: nil},
		{args: []string{"README.md"}, dash: -1, wantFrom: "", wantTo: "", wantPaths: []string{"README.md"}},
		{args: []string{"1", "README.md"}, dash: -1, wantFrom: "1", wantTo: "", wantPaths: []string{"README.md"}},
		{args: []string{"1", "2", "README.md"}, dash: 2, wantFrom: "1", wantTo: "2", wantPaths: []string{"README.md"}},
		{args: []string{"bogus"}, dash: -1, wantFrom: "bogus", wantTo: "", wantPaths: nil},
	}
	for _, tc := range cases {
		from, to, paths, err := parseDiffArguments(store, tc.args, tc.dash)
		if err != nil {
			t.Fatalf("parseDiffArguments(%v, %d): %v", tc.args, tc.dash, err)
		}
		if from != tc.wantFrom || to != tc.wantTo || !slices.Equal(paths, tc.wantPaths) {
			t.Errorf("parseDiffArguments(%v, %d) = (%q, %q, %v), want (%q, %q, %v)",
				tc.args, tc.dash, from, to, paths, tc.wantFrom, tc.wantTo, tc.wantPaths)
		}
	}
}

func TestWriteCheckpointReportHints(t *testing.T) {
	fullHint := "Run `prison checkpoint diff --full` to see all changes.\n"
	saveHint := "Run `prison checkpoint` to save these changes.\n"
	cases := []struct {
		name     string
		targetID string
		withheld int
		want     string
	}{
		{
			name: "live without withheld",
			want: "\n" + saveHint,
		},
		{
			name:     "live with withheld",
			withheld: 2,
			want:     fullHint + "\n" + saveHint,
		},
		{
			name:     "between without withheld",
			targetID: "0002",
			want:     "",
		},
		{
			name:     "between with withheld",
			targetID: "0002",
			withheld: 1,
			want:     fullHint,
		},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		writeCheckpointReportHints(&buf, tc.targetID, tc.withheld)
		if buf.String() != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, buf.String(), tc.want)
		}
	}
}
