package cli

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"prison/internal/ui"
)

func TestCheckpointCLIDedupGitignoreDiffBetweenPathRestoreAndStepGit(
	t *testing.T,
) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	tempRoot := t.TempDir()
	prisonRoot := filepath.Join(tempRoot, "prison-root")
	projectDir := filepath.Join(tempRoot, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newTestCLI(t, testCLIOptions{
		RootDir: prisonRoot,
		WorkDir: projectDir,
		Env: map[string]string{
			"PRISON_PAGER":     "",
			"PRISON_DIFF_TOOL": "",
		},
	})
	execCheckpointCLI := func(args ...string) (string, string, error) {
		t.Helper()
		return harness.run(t, append([]string{"checkpoint"}, args...)...)
	}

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
	writeTestFile(t, filepath.Join(projectDir, ".gitignore"), "build/\n")
	writeTestFile(t, filepath.Join(projectDir, "build", "ignored.bin"), "junk")
	writeTestFile(t, filepath.Join(projectDir, "src", "app.go"),
		"package main // v1\n")
	writeTestFile(t, filepath.Join(projectDir, "notes.txt"), "n1\n")
	gitRun("add", ".")
	gitRun("commit", "-m", "v1")

	// Initial checkpoint: .gitignore excludes build/ignored.bin -> 4 entries.
	out, _, err := execCheckpointCLI()
	if err != nil {
		t.Fatalf("checkpoint take 1: %v", err)
	}
	if !strings.Contains(out, "checkpoint 0001 recorded, 4 entries") {
		t.Fatalf("unexpected take output: %q", out)
	}

	// Bare `prison checkpoint` again with no changes skips duplicate.
	out, _, err = execCheckpointCLI()
	if err != nil {
		t.Fatalf("checkpoint duplicate: %v", err)
	}
	if !strings.Contains(out, "no changes since checkpoint 0001") {
		t.Fatalf("expected no-op message, got %q", out)
	}

	// `--allow-empty` forces a snapshot when explicitly requested.
	out, _, err = execCheckpointCLI("take", "--allow-empty", "forced")
	if err != nil || !strings.Contains(out, "checkpoint 0002 recorded") {
		t.Fatalf("checkpoint take --allow-empty: %q, %v", out, err)
	}

	// Edit files, commit v2, take checkpoint 0003.
	writeTestFile(t, filepath.Join(projectDir, "src", "app.go"),
		"package main // v2\n")
	writeTestFile(t, filepath.Join(projectDir, "notes.txt"), "n2\n")
	gitRun("add", ".")
	gitRun("commit", "-m", "v2")

	out, _, err = execCheckpointCLI("take", "v2")
	if err != nil || !strings.Contains(out, "checkpoint 0003 recorded") {
		t.Fatalf("checkpoint take v2: %q, %v", out, err)
	}

	// Checkpoint-to-checkpoint diff filtered to src/app.go exits 1 and omits
	// notes.txt.
	out, _, err = execCheckpointCLI("diff", "1", "3", "--", "src/app.go")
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
	_, _, err = execCheckpointCLI("back")
	if err != nil {
		t.Fatalf("back without --git: %v", err)
	}
	_, _, err = execCheckpointCLI("forward")
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	out, _, err = execCheckpointCLI("back", "--git")
	if err != nil {
		t.Fatalf("back --git: %v", err)
	}
	if !strings.Contains(out, "restored git state") {
		t.Fatalf("back --git output missing git restore:\n%s", out)
	}

	// Restore forward with --git back to 0003, then restore only src/app.go.
	if _, _, err := execCheckpointCLI("forward", "--git"); err != nil {
		t.Fatalf("forward --git: %v", err)
	}
	_, _, err = execCheckpointCLI("restore", "1", "src/app.go")
	if err != nil {
		t.Fatalf("restore 1 src/app.go: %v", err)
	}
	appData, _ := os.ReadFile(filepath.Join(projectDir, "src", "app.go"))
	notesData, _ := os.ReadFile(filepath.Join(projectDir, "notes.txt"))
	if string(appData) != "package main // v1\n" || string(notesData) != "n2\n" {
		t.Fatalf("after path restore: app=%q, notes=%q", appData, notesData)
	}

	// Live diff output includes the CLI hint to save changes.
	out, _, err = execCheckpointCLI("diff")
	if !errors.As(err, &exitErr) || exitErr.Status != 1 {
		t.Fatalf("live diff exit = %v, want status 1", err)
	}
	wantHint := "Run `prison checkpoint` to save these changes."
	if !strings.Contains(out, wantHint) {
		t.Fatalf("live diff missing CLI save hint:\n%s", out)
	}
}

func TestParseDiffArgumentsForms(t *testing.T) {
	t.Parallel()
	storeDir := t.TempDir()
	projectDir := t.TempDir()
	writeTestFile(t, filepath.Join(projectDir, "README.md"), "hi\n")

	harness := newTestCLI(t, testCLIOptions{
		RootDir: storeDir,
		WorkDir: projectDir,
	})
	env, err := harness.loadEnvironment(ui.NewConsole(nil, nil, nil))
	if err != nil {
		t.Fatalf("loadEnvironment: %v", err)
	}
	current, err := env.OpenCurrent()
	if err != nil {
		t.Fatalf("OpenCurrent: %v", err)
	}
	store, err := current.OpenCheckpointStore()
	if err != nil {
		t.Fatalf("OpenCheckpointStore: %v", err)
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
		if from != tc.wantFrom || to != tc.wantTo ||
			!slices.Equal(paths, tc.wantPaths) {
			t.Errorf("parseDiffArguments(%v, %d) = (%q, %q, %v), want (%q, %q, %v)",
				tc.args, tc.dash, from, to, paths,
				tc.wantFrom, tc.wantTo, tc.wantPaths)
		}
	}
}

func TestWriteCheckpointReportHints(t *testing.T) {
	t.Parallel()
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

func TestConsoleForPreservesErrIsTerminal(t *testing.T) {
	t.Parallel()
	base := &ui.Console{
		In:            strings.NewReader(""),
		Out:           &bytes.Buffer{},
		Err:           &bytes.Buffer{},
		ErrIsTerminal: func() bool { return true },
	}
	application := &app{console: base}
	command := &cobra.Command{}
	command.SetOut(&bytes.Buffer{})
	command.SetErr(base.Err)
	command.SetIn(base.In)

	derived := application.consoleFor(command)
	if derived == base {
		t.Fatal("consoleFor returned base despite overridden stdout")
	}
	if !derived.StderrIsTerminal() {
		t.Fatal("derived.StderrIsTerminal() = false, want true from base")
	}
}
