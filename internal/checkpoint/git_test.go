package checkpoint

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", dir}, args...)...)
	command.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func initTestRepo(t *testing.T) (*Store, string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	store := newTestStore(t, DefaultIgnores...)
	dir := store.Project
	runTestGit(t, dir, "init", "-b", "main")
	writeProjectFile(t, store, "app.txt", "v1\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "initial")
	firstSHA := runTestGit(t, dir, "rev-parse", "HEAD")
	return store, dir, firstSHA
}

func TestCaptureAndDiffGitState(t *testing.T) {
	store, dir, firstSHA := initTestRepo(t)
	runTestGit(t, dir, "tag", "v1")
	runTestGit(t, dir, "pack-refs", "--all")
	// Add a remote-tracking ref to verify it is ignored.
	runTestGit(t, dir, "update-ref", "refs/remotes/origin/main", firstSHA)

	taken := mustTake(t, store, "base")
	if taken.Git == nil {
		t.Fatal("Metadata.Git = nil, want captured state")
	}
	if taken.Git.Head != "ref: refs/heads/main" {
		t.Fatalf("Head = %q, want ref: refs/heads/main", taken.Git.Head)
	}
	if taken.Git.Refs["refs/heads/main"] != firstSHA || taken.Git.Refs["refs/tags/v1"] != firstSHA {
		t.Fatalf("Refs = %v", taken.Git.Refs)
	}
	if _, hasRemote := taken.Git.Refs["refs/remotes/origin/main"]; hasRemote {
		t.Fatalf("Refs included remote ref: %v", taken.Git.Refs)
	}

	changes, err := store.GitDiff(taken.ID)
	if err != nil || len(changes) != 0 {
		t.Fatalf("GitDiff before changes = %v, %v", changes, err)
	}

	runTestGit(t, dir, "checkout", "-b", "feature")
	writeProjectFile(t, store, "app.txt", "v2\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "second")
	runTestGit(t, dir, "tag", "-d", "v1")

	changes, err = store.GitDiff(taken.ID)
	if err != nil {
		t.Fatalf("GitDiff: %v", err)
	}
	var formatted []string
	for _, change := range changes {
		formatted = append(formatted, FormatGitChange(change))
	}
	joined := strings.Join(formatted, "\n")
	if !strings.Contains(joined, "HEAD moved main -> feature") ||
		!strings.Contains(joined, "refs/heads/feature added") ||
		!strings.Contains(joined, "refs/tags/v1 deleted") {
		t.Fatalf("GitDiff formatted =\n%s", joined)
	}

	var report bytes.Buffer
	treeChanges, _, _, _, err := store.Diff(taken.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteReport(&report, store, taken.ID, treeChanges,
		ReportOptions{GitChanges: changes}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report.String(), "HEAD moved main -> feature") {
		t.Fatalf("report missing git change:\n%s", report.String())
	}
}

func TestRestoreWithAndWithoutGit(t *testing.T) {
	store, dir, firstSHA := initTestRepo(t)
	runTestGit(t, dir, "tag", "v1")

	base := mustTake(t, store, "base")

	// Simulate an agent switching branches, committing, moving main, and deleting a tag.
	writeProjectFile(t, store, "app.txt", "v2\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "agent commit on main")
	secondSHA := runTestGit(t, dir, "rev-parse", "HEAD")

	runTestGit(t, dir, "checkout", "-b", "agent-branch")
	writeProjectFile(t, store, "extra.txt", "branch file\n", 0o644)
	runTestGit(t, dir, "add", "extra.txt")
	runTestGit(t, dir, "commit", "-m", "agent branch commit")
	agentBranchSHA := runTestGit(t, dir, "rev-parse", "HEAD")
	runTestGit(t, dir, "tag", "-d", "v1")

	// Default restore leaves git refs and HEAD untouched.
	if _, err := store.RestoreWithOptions(base.ID, RestoreOptions{}); err != nil {
		t.Fatalf("RestoreWithOptions (default): %v", err)
	}
	if got := runTestGit(t, dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "agent-branch" {
		t.Fatalf("default restore changed HEAD to %q", got)
	}
	if got := runTestGit(t, dir, "rev-parse", "refs/heads/main"); got != secondSHA {
		t.Fatalf("default restore changed main to %q", got)
	}

	// Restore with --git brings back main, v1, HEAD, and syncs index, while keeping agent-branch.
	result, err := store.RestoreWithOptions(base.ID, RestoreOptions{Git: true})
	if err != nil {
		t.Fatalf("RestoreWithOptions(Git): %v", err)
	}
	if result.Git == nil {
		t.Fatal("result.Git = nil")
	}
	if !result.Git.HeadChanged || result.Git.RestoredRefs != 2 {
		t.Fatalf("result.Git = %+v", result.Git)
	}
	if !slices.Equal(result.Git.KeptNewRefs, []string{"refs/heads/agent-branch"}) {
		t.Fatalf("KeptNewRefs = %v, want [refs/heads/agent-branch]", result.Git.KeptNewRefs)
	}
	if got := runTestGit(t, dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "main" {
		t.Fatalf("HEAD = %q, want main", got)
	}
	if got := runTestGit(t, dir, "rev-parse", "refs/heads/main"); got != firstSHA {
		t.Fatalf("main = %q, want %q", got, firstSHA)
	}
	if got := runTestGit(t, dir, "rev-parse", "refs/tags/v1"); got != firstSHA {
		t.Fatalf("v1 = %q, want %q", got, firstSHA)
	}
	if got := runTestGit(t, dir, "rev-parse", "refs/heads/agent-branch"); got != agentBranchSHA {
		t.Fatalf("agent-branch = %q, want %q", got, agentBranchSHA)
	}
	if status := runTestGit(t, dir, "status", "--porcelain"); status != "" {
		t.Fatalf("git status after restore --git = %q, want clean", status)
	}

	// Automatic safety checkpoint captured the pre-restore git state too.
	autoMeta, err := store.Metadata(result.Automatic)
	if err != nil {
		t.Fatal(err)
	}
	if autoMeta.Git == nil || autoMeta.Git.Head != "ref: refs/heads/agent-branch" {
		t.Fatalf("automatic checkpoint git = %+v", autoMeta.Git)
	}
}

func TestRestoreGitDetachedHead(t *testing.T) {
	store, dir, firstSHA := initTestRepo(t)
	runTestGit(t, dir, "checkout", "--detach", firstSHA)

	detached := mustTake(t, store, "detached")
	if detached.Git == nil || detached.Git.Head != firstSHA {
		t.Fatalf("detached Git = %+v, want Head=%s", detached.Git, firstSHA)
	}

	runTestGit(t, dir, "checkout", "main")
	writeProjectFile(t, store, "app.txt", "changed\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "on main")

	if _, err := store.RestoreWithOptions(detached.ID, RestoreOptions{Git: true}); err != nil {
		t.Fatalf("RestoreWithOptions(detached): %v", err)
	}
	headData, err := os.ReadFile(filepath.Join(dir, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(headData)) != firstSHA {
		t.Fatalf("HEAD = %q, want detached %s", strings.TrimSpace(string(headData)), firstSHA)
	}
}

func TestRestoreGitPreflightGuards(t *testing.T) {
	// Non-git project refuses --git.
	nonGit := newTestStore(t, DefaultIgnores...)
	writeProjectFile(t, nonGit, "a.txt", "hi\n", 0o644)
	snap := mustTake(t, nonGit, "plain")
	if _, err := nonGit.RestoreWithOptions(snap.ID, RestoreOptions{Git: true}); err == nil ||
		!strings.Contains(err.Error(), "no recorded git state") {
		t.Fatalf("RestoreWithOptions(non-git) = %v, want error", err)
	}

	// Merge in progress refuses --git without modifying working tree.
	store, dir, _ := initTestRepo(t)
	base := mustTake(t, store, "base")
	writeProjectFile(t, store, "app.txt", "dirty\n", 0o644)
	if err := os.WriteFile(filepath.Join(dir, ".git", "MERGE_HEAD"),
		[]byte(strings.Repeat("a", 40)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RestoreWithOptions(base.ID, RestoreOptions{Git: true}); err == nil ||
		!strings.Contains(err.Error(), "MERGE_HEAD") {
		t.Fatalf("RestoreWithOptions(MERGE_HEAD) = %v, want MERGE_HEAD error", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "app.txt")); err != nil || string(data) != "dirty\n" {
		t.Fatalf("working tree changed on failed preflight: %q, %v", string(data), err)
	}
	os.Remove(filepath.Join(dir, ".git", "MERGE_HEAD"))

	// Missing object refuses --git before touching anything.
	missingTarget := &GitState{
		Head: "ref: refs/heads/main",
		Refs: map[string]string{"refs/heads/main": strings.Repeat("b", 40)},
	}
	if err := CheckGitRestorableWithBackup(dir, "", missingTarget); err == nil ||
		!strings.Contains(err.Error(), "no longer in the repository") {
		t.Fatalf("CheckGitRestorableWithBackup(missing) = %v, want missing object error", err)
	}
}

func TestRestoreGitRecoversGarbageCollectedCommitsAndPrunesNewRefs(t *testing.T) {
	store, dir, firstSHA := initTestRepo(t)
	writeProjectFile(t, store, "app.txt", "v2\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "second commit")
	secondSHA := runTestGit(t, dir, "rev-parse", "HEAD")
	runTestGit(t, dir, "tag", "v2")

	snap := mustTake(t, store, "at v2")

	// Simulate an inmate resetting history, creating a throwaway branch, and running aggressive GC.
	runTestGit(t, dir, "tag", "-d", "v2")
	runTestGit(t, dir, "reset", "--hard", firstSHA)
	runTestGit(t, dir, "checkout", "-b", "agent-throwaway")
	writeProjectFile(t, store, "app.txt", "throwaway\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "throwaway")
	runTestGit(t, dir, "reflog", "expire", "--expire=now", "--all")
	runTestGit(t, dir, "gc", "--prune=now", "--quiet")

	// Verify secondSHA was genuinely purged from the working repo.
	checkCmd := exec.Command("git", "-C", dir, "cat-file", "-e", secondSHA)
	if err := checkCmd.Run(); err == nil {
		t.Fatalf("expected commit %s to be pruned from project repo before restore", secondSHA)
	}

	// Restore without --git reports GitDrift.
	nonGitRes, err := store.RestoreWithOptions(snap.ID, RestoreOptions{})
	if err != nil {
		t.Fatalf("RestoreWithOptions without --git: %v", err)
	}
	if len(nonGitRes.GitDrift) == 0 {
		t.Errorf("GitDrift = empty, want detected ref drift")
	}

	// Restore with --git and PruneRefs recovers secondSHA from checkpoints/git and deletes agent-throwaway.
	result, err := store.RestoreWithOptions(snap.ID, RestoreOptions{
		Git:       true,
		PruneRefs: true,
	})
	if err != nil {
		t.Fatalf("RestoreWithOptions(Git+PruneRefs): %v", err)
	}
	if result.Git == nil || result.Git.ObjectsRestored == 0 {
		t.Fatalf("result.Git = %+v, want ObjectsRestored > 0", result.Git)
	}
	if !slices.Equal(result.Git.PrunedRefs, []string{"refs/heads/agent-throwaway"}) {
		t.Fatalf("PrunedRefs = %v, want [refs/heads/agent-throwaway]", result.Git.PrunedRefs)
	}
	if got := runTestGit(t, dir, "rev-parse", "HEAD"); got != secondSHA {
		t.Fatalf("HEAD = %s, want %s", got, secondSHA)
	}
	if got := runTestGit(t, dir, "rev-parse", "refs/tags/v2"); got != secondSHA {
		t.Fatalf("v2 tag = %s, want %s", got, secondSHA)
	}
	if status := runTestGit(t, dir, "status", "--porcelain"); status != "" {
		t.Fatalf("git status = %q, want clean", status)
	}
}

func TestStepRestoreWithGit(t *testing.T) {
	store, dir, firstSHA := initTestRepo(t)
	firstSnap := mustTake(t, store, "v1")

	writeProjectFile(t, store, "app.txt", "v2\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "v2")
	secondSHA := runTestGit(t, dir, "rev-parse", "HEAD")
	secondSnap := mustTake(t, store, "v2")

	// Stepping back with Git: true restores both files and HEAD commit.
	if _, err := store.RestoreWithoutAutomaticWithOptions(firstSnap.ID, RestoreOptions{Git: true}); err != nil {
		t.Fatalf("step back --git: %v", err)
	}
	if got := runTestGit(t, dir, "rev-parse", "HEAD"); got != firstSHA {
		t.Fatalf("HEAD after back --git = %s, want %s", got, firstSHA)
	}

	// Stepping forward with Git: true moves HEAD forward again.
	if _, err := store.RestoreWithoutAutomaticWithOptions(secondSnap.ID, RestoreOptions{Git: true}); err != nil {
		t.Fatalf("step forward --git: %v", err)
	}
	if got := runTestGit(t, dir, "rev-parse", "HEAD"); got != secondSHA {
		t.Fatalf("HEAD after forward --git = %s, want %s", got, secondSHA)
	}
}

func TestTakeSurfacesNonFatalGitCaptureAndBackupWarnings(t *testing.T) {
	store, dir, _ := initTestRepo(t)

	err := os.WriteFile(store.GitBackupDir(), []byte("not-a-dir"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	taken, created, err := store.TakeWithOptions(
		"backup warning", TakeOptions{})
	if err != nil || !created {
		t.Fatalf("TakeWithOptions(backup blocked) = %v, %v", created, err)
	}
	if !strings.Contains(strings.Join(taken.Warnings, "\n"),
		"cannot back up git objects") {
		t.Errorf("Warnings = %v, want git backup warning", taken.Warnings)
	}

	headPath := filepath.Join(dir, ".git", "HEAD")
	if err := os.Remove(headPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(headPath, 0o755); err != nil {
		t.Fatal(err)
	}
	taken, created, err = store.TakeWithOptions(
		"capture warning", TakeOptions{})
	if err != nil || !created {
		t.Fatalf("TakeWithOptions(capture broken) = %v, %v", created, err)
	}
	if !strings.Contains(strings.Join(taken.Warnings, "\n"),
		"cannot capture git state") {
		t.Errorf("Warnings = %v, want git capture warning", taken.Warnings)
	}
}

func TestSafeGitEnvironmentFiltersRepoAndConfigOverrides(t *testing.T) {
	store, dir, firstSHA := initTestRepo(t)
	first := mustTake(t, store, "first")

	writeProjectFile(t, store, "app.txt", "v2\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "second")

	bogusDir := filepath.Join(t.TempDir(), "bogus.git")
	blocked := map[string]string{
		"GIT_DIR":                          bogusDir,
		"GIT_WORK_TREE":                    t.TempDir(),
		"GIT_INDEX_FILE":                   filepath.Join(t.TempDir(), "idx"),
		"GIT_COMMON_DIR":                   bogusDir,
		"GIT_OBJECT_DIRECTORY":             filepath.Join(bogusDir, "objects"),
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": bogusDir,
		"GIT_CONFIG":                       filepath.Join(t.TempDir(), "cfg"),
		"GIT_CONFIG_PARAMETERS":            "'core.hooksPath=/bad'",
		"GIT_CONFIG_COUNT":                 "1",
		"GIT_CONFIG_KEY_0":                 "core.hooksPath",
		"GIT_CONFIG_VALUE_0":               "/bad",
		"GIT_REFERENCE_BACKEND":            "reftable",
		"GIT_DEFAULT_HASH":                 "sha256",
		"GIT_TEMPLATE_DIR":                 filepath.Join(t.TempDir(), "tpl"),
		"GIT_QUARANTINE_PATH":              filepath.Join(t.TempDir(), "quar"),
	}
	t.Run("restore ignores blocked git env vars", func(t *testing.T) {
		for key, value := range blocked {
			t.Setenv(key, value)
		}
		t.Setenv("GIT_COMMITTER_NAME", "   ")
		t.Setenv("GIT_COMMITTER_EMAIL", "")

		env := safeGitEnvironment()
		for _, entry := range env {
			key, _, _ := strings.Cut(entry, "=")
			if _, isBlocked := blocked[key]; isBlocked {
				t.Errorf("safeGitEnvironment kept %q", entry)
			}
		}
		if !slices.Contains(env, "GIT_COMMITTER_NAME=prison") ||
			!slices.Contains(env, "GIT_COMMITTER_EMAIL=prison@local") {
			t.Errorf("safeGitEnvironment did not replace blank committer vars: %v",
				env)
		}

		if _, err := store.RestoreWithOptions(first.ID, RestoreOptions{
			Git: true,
		}); err != nil {
			t.Fatalf("RestoreWithOptions(Git) with GIT_DIR set: %v", err)
		}
	})
	if got := runTestGit(t, dir, "rev-parse", "HEAD"); got != firstSHA {
		t.Errorf("HEAD = %q, want %q", got, firstSHA)
	}
	if _, err := os.Stat(bogusDir); !os.IsNotExist(err) {
		t.Errorf("bogus GIT_DIR exists: %v", err)
	}
}

func TestRestoreGitUnbornBranchWithoutPruneRefsKeepsIndexSynced(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	store := newTestStore(t, DefaultIgnores...)
	dir := store.Project
	runTestGit(t, dir, "init", "-b", "main")
	unborn := mustTake(t, store, "unborn")

	writeProjectFile(t, store, "app.txt", "v1\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "initial")
	commitSHA := runTestGit(t, dir, "rev-parse", "HEAD")

	// An extra staged file makes the index differ from `HEAD` before restore.
	writeProjectFile(t, store, "staged.txt", "staged\n", 0o644)
	runTestGit(t, dir, "add", "staged.txt")

	result, err := store.RestoreWithOptions(unborn.ID, RestoreOptions{
		Git:       true,
		PruneRefs: false,
	})
	if err != nil {
		t.Fatalf("RestoreWithOptions: %v", err)
	}
	if result.Git == nil || !result.Git.IndexSynced {
		t.Fatalf("result.Git = %+v, want IndexSynced=true", result.Git)
	}
	if got := runTestGit(t, dir, "rev-parse", "HEAD"); got != commitSHA {
		t.Fatalf("HEAD = %q, want %q", got, commitSHA)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "index")); err != nil {
		t.Fatalf(".git/index missing after non-pruning restore: %v", err)
	}
	if staged := runTestGit(t, dir, "diff", "--cached", "--name-only"); staged != "" {
		t.Errorf("staged changes after restore = %q, want empty", staged)
	}
	if tracked := runTestGit(t, dir, "ls-files"); tracked != "app.txt" {
		t.Errorf("git ls-files = %q, want app.txt", tracked)
	}
}

func TestRestoreGitUnbornBranchWithPruneRefsRemovesIndexAndSurfacesError(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	store := newTestStore(t, DefaultIgnores...)
	dir := store.Project
	runTestGit(t, dir, "init", "-b", "main")
	unborn := mustTake(t, store, "unborn")

	writeProjectFile(t, store, "app.txt", "v1\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "initial")

	result, err := store.RestoreWithOptions(unborn.ID, RestoreOptions{
		Git:       true,
		PruneRefs: true,
	})
	if err != nil {
		t.Fatalf("RestoreWithOptions(PruneRefs): %v", err)
	}
	if result.Git == nil || !result.Git.IndexSynced {
		t.Fatalf("result.Git = %+v, want IndexSynced=true", result.Git)
	}
	indexPath := filepath.Join(dir, ".git", "index")
	if _, err := os.Stat(indexPath); !os.IsNotExist(err) {
		t.Fatalf(".git/index = %v, want not exist", err)
	}

	// A non-empty directory at `.git/index` makes index removal fail.
	if err := os.MkdirAll(filepath.Join(indexPath, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitResult, err := RestoreGitStateWithOptions(dir, unborn.Git, GitRestoreOptions{
		PruneRefs: true,
	})
	if err == nil || !strings.Contains(err.Error(), "cannot sync git index") {
		t.Fatalf("RestoreGitStateWithOptions(unremovable index) = %+v, %v",
			gitResult, err)
	}
	if gitResult.IndexSynced {
		t.Error("IndexSynced = true after index removal error, want false")
	}
}
