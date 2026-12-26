package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRestoreRemovesAndRecreates(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "keep.txt", "one\n", 0o644)
	writeProjectFile(t, store, "run.sh", "#!/bin/sh\n", 0o755)
	writeProjectFile(t, store, "src/main.go", "package main\n", 0o644)
	if err := os.Symlink("keep.txt",
		filepath.Join(store.Project, "alias.txt")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	mustTake(t, store, "original")

	writeProjectFile(t, store, "keep.txt", "two\n", 0o644)
	writeProjectFile(t, store, "later/extra.txt", "extra\n", 0o644)
	if err := os.Chmod(
		filepath.Join(store.Project, "run.sh"), 0o644); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	if err := os.RemoveAll(
		filepath.Join(store.Project, "src")); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if err := os.Remove(
		filepath.Join(store.Project, "alias.txt")); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	result, err := store.RestoreWithOptions("1", RestoreOptions{})
	if err != nil {
		t.Fatalf("RestoreWithOptions: %v", err)
	}
	if result.Automatic != "0002" {
		t.Errorf("Automatic = %q, want 0002", result.Automatic)
	}
	if result.Written != 5 {
		t.Errorf("Written = %d, want 5", result.Written)
	}
	if result.Removed != 2 {
		t.Errorf("Removed = %d, want 2", result.Removed)
	}

	automatic, err := store.Metadata(result.Automatic)
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	if automatic.Label != "automatic, before restoring 0001" {
		t.Errorf("Label = %q, want %q", automatic.Label,
			"automatic, before restoring 0001")
	}

	content, err := os.ReadFile(filepath.Join(store.Project, "keep.txt"))
	if err != nil || string(content) != "one\n" {
		t.Errorf("keep.txt = %q, %v, want one", content, err)
	}
	information, err := os.Lstat(filepath.Join(store.Project, "run.sh"))
	if err != nil || information.Mode().Perm() != 0o755 {
		t.Errorf("run.sh mode = %v, %v, want 0755", information.Mode(), err)
	}
	if _, err := os.Stat(
		filepath.Join(store.Project, "src/main.go")); err != nil {
		t.Errorf("Stat(src/main.go) = %v, want nil", err)
	}
	if _, err := os.Lstat(
		filepath.Join(store.Project, "later")); !os.IsNotExist(err) {
		t.Error("later exists, want removed")
	}
	target, err := os.Readlink(filepath.Join(store.Project, "alias.txt"))
	if err != nil || target != "keep.txt" {
		t.Errorf("alias.txt = %q, %v, want a link to keep.txt", target, err)
	}
	if head, ok := store.Head(); !ok || head != "0001" {
		t.Errorf("Head = %q, %v, want 0001", head, ok)
	}

	changes := Compare(mustManifest(t, store, "0001"), mustScan(t, store))
	if !changes.Empty() {
		t.Errorf("the tree still differs from the checkpoint: %+v", changes)
	}
}

func mustScan(t *testing.T, store *Store) Manifest {
	t.Helper()
	manifest, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	return manifest
}

func TestRestoreWithoutAutomaticTakesNothing(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "one\n", 0o644)
	mustTake(t, store, "first")
	writeProjectFile(t, store, "a.txt", "two\n", 0o644)
	mustTake(t, store, "second")

	result, err := store.RestoreWithoutAutomaticWithOptions("0001", RestoreOptions{})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if result.Automatic != "" {
		t.Errorf("Automatic = %q, want empty", result.Automatic)
	}
	checkpoints, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(checkpoints) != 2 {
		t.Errorf("List = %d checkpoints, want 2", len(checkpoints))
	}
	content, err := os.ReadFile(filepath.Join(store.Project, "a.txt"))
	if err != nil || string(content) != "one\n" {
		t.Errorf("a.txt = %q, %v, want one", content, err)
	}
}

func TestRestoreReportsMissingObject(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "one\n", 0o644)
	mustTake(t, store, "")
	writeProjectFile(t, store, "a.txt", "two\n", 0o644)
	writeProjectFile(t, store, "b.txt", "b\n", 0o644)
	mustTake(t, store, "")
	manifest := mustManifest(t, store, "0001").Index()
	if err := os.Remove(
		mustBlobPath(t, store, manifest["a.txt"].Digest)); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	_, err := store.RestoreWithoutAutomaticWithOptions("0001", RestoreOptions{})
	if err == nil || !strings.Contains(err.Error(), "a.txt") {
		t.Errorf("RestoreWithoutAutomaticWithOptions = %v, want an error that names a.txt", err)
	}
	_, err = store.RestoreWithOptions("0001", RestoreOptions{})
	if err == nil || !strings.Contains(err.Error(), "a.txt") {
		t.Errorf("RestoreWithOptions = %v, want an error that names a.txt", err)
	}
	if got := readProject(t, store, "b.txt"); got != "b\n" {
		t.Errorf("b.txt = %q, want b", got)
	}
	if got := readProject(t, store, "a.txt"); got != "two\n" {
		t.Errorf("a.txt = %q, want two", got)
	}
	if checkpoints, _ := store.List(); len(checkpoints) != 2 {
		t.Errorf("List = %d checkpoints, want 2", len(checkpoints))
	}
}

func TestRestoreWithoutAutomaticRefusesLocalChanges(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "one\n", 0o644)
	mustTake(t, store, "")
	writeProjectFile(t, store, "a.txt", "two\n", 0o644)
	mustTake(t, store, "")
	writeProjectFile(t, store, "a.txt", "unsaved\n", 0o644)

	_, err := store.RestoreWithoutAutomaticWithOptions("0001", RestoreOptions{})
	if err == nil || !strings.Contains(err.Error(),
		"the project changed since checkpoint 0002") {
		t.Errorf("RestoreWithoutAutomaticWithOptions = %v, want a refusal", err)
	}
	if got := readProject(t, store, "a.txt"); got != "unsaved\n" {
		t.Errorf("a.txt = %q, want unsaved", got)
	}
}

func TestRestoreKeepsIgnoredFiles(t *testing.T) {
	store := newTestStore(t, "*.log")
	writeProjectFile(t, store, "a.txt", "a\n", 0o644)
	mustTake(t, store, "")
	writeProjectFile(t, store, "cache/tracked.txt", "t\n", 0o644)
	writeProjectFile(t, store, "cache/kept.log", "log\n", 0o644)
	writeProjectFile(t, store, "x/kept.log", "log\n", 0o644)
	removeProject(t, store, "a.txt")
	mkdirProject(t, store, "a.txt")
	writeProjectFile(t, store, "a.txt/kept.log", "log\n", 0o644)

	_, err := store.RestoreWithOptions("0001", RestoreOptions{})
	if err == nil || !strings.Contains(err.Error(), "a.txt") {
		t.Errorf("RestoreWithOptions = %v, want an error that names a.txt", err)
	}
	for _, path := range []string{
		"cache/kept.log", "x/kept.log", "a.txt/kept.log",
	} {
		if got := readProject(t, store, path); got != "log\n" {
			t.Errorf("%s = %q, want log", path, got)
		}
	}
	if _, err := os.Lstat(filepath.Join(
		store.Project, "cache/tracked.txt")); !os.IsNotExist(err) {
		t.Errorf("Lstat(cache/tracked.txt) = %v, want not exist", err)
	}
}

func TestWriteEntryStaysInsideTheProject(t *testing.T) {
	store := newTestStore(t)
	outside := filepath.Join(filepath.Dir(store.Project), "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	linkProject(t, store, "dir", "../outside")
	root, err := os.OpenRoot(store.Project)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()

	for _, entry := range []Entry{
		{Kind: KindFile, Path: "dir/f"},
		{Kind: KindLink, Path: "dir/f"},
		{Kind: KindDirectory, Path: "dir/f"},
	} {
		if err := WriteEntry(root, entry, []byte("x")); err == nil {
			t.Errorf("WriteEntry(%s) = nil, want an error", entry.Kind)
		}
	}
	if children, _ := os.ReadDir(outside); len(children) != 0 {
		t.Errorf("outside = %d entries, want none", len(children))
	}
}

func TestStepOrderingWithGaps(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "a\n", 0o644)
	for _, identifier := range []string{"0001", "0005", "0009", "0012"} {
		writeSnapshotByHand(t, store, identifier)
	}

	if err := store.SetHead("0009"); err != nil {
		t.Fatalf("SetHead: %v", err)
	}
	if target, err := store.Step(-1); err != nil || target != "0005" {
		t.Errorf("Step(-1) from 0009 = %q, %v, want 0005", target, err)
	}
	if target, err := store.Step(+1); err != nil || target != "0012" {
		t.Errorf("Step(+1) from 0009 = %q, %v, want 0012", target, err)
	}

	if err := store.SetHead("0001"); err != nil {
		t.Fatalf("SetHead: %v", err)
	}
	_, err := store.Step(-1)
	if err == nil || !strings.Contains(err.Error(),
		"checkpoint 0001 is the earliest one") {
		t.Errorf("Step(-1) from 0001 = %v, want an error", err)
	}

	if err := store.SetHead("0012"); err != nil {
		t.Fatalf("SetHead: %v", err)
	}
	_, err = store.Step(+1)
	if err == nil || !strings.Contains(err.Error(),
		"checkpoint 0012 is the latest one") {
		t.Errorf("Step(+1) from 0012 = %v, want an error", err)
	}

	if err := store.SetHead("0007"); err != nil {
		t.Fatalf("SetHead: %v", err)
	}
	if target, err := store.Step(-1); err != nil || target != "0009" {
		t.Errorf("Step(-1) with a stale HEAD = %q, %v, want 0009", target, err)
	}

	empty := newTestStore(t)
	if _, err := empty.Step(-1); err == nil ||
		!strings.Contains(err.Error(), "no checkpoints for this project") {
		t.Errorf("Step on an empty store = %v, want an error", err)
	}
}

func TestStepThenRestoreMovesHead(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "one\n", 0o644)
	mustTake(t, store, "")
	writeProjectFile(t, store, "a.txt", "two\n", 0o644)
	mustTake(t, store, "")

	target, err := store.Step(-1)
	if err != nil {
		t.Fatalf("Step: %v", err)
	}
	if _, err := store.RestoreWithoutAutomaticWithOptions(target, RestoreOptions{}); err != nil {
		t.Fatalf("RestoreWithoutAutomaticWithOptions(%s): %v", target, err)
	}
	if head, ok := store.Head(); !ok || head != "0001" {
		t.Errorf("Head = %q, %v, want 0001", head, ok)
	}
	if _, err := store.Manifest("0003"); err == nil {
		t.Error("Manifest(0003) = nil error, want no checkpoint")
	}
}

func TestWriteEntry(t *testing.T) {
	project := t.TempDir()
	root, err := os.OpenRoot(project)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()
	if err := WriteEntry(root,
		Entry{Kind: KindDirectory, Path: "nested/inner"}, nil); err != nil {
		t.Fatalf("WriteEntry: %v", err)
	}
	if information, err := os.Stat(
		filepath.Join(project, "nested/inner")); err != nil ||
		!information.IsDir() {
		t.Errorf("nested/inner = not a directory, %v, want a directory", err)
	}

	entry := Entry{Kind: KindFile, Mode: 0o600, Path: "nested/secret.txt"}
	if err := WriteEntry(root, entry, []byte("hush\n")); err != nil {
		t.Fatalf("WriteEntry: %v", err)
	}
	information, err := os.Lstat(filepath.Join(project, "nested/secret.txt"))
	if err != nil || information.Mode().Perm() != 0o600 {
		t.Errorf("secret.txt mode = %v, %v, want 0600", information.Mode(), err)
	}
	if _, err := os.Lstat(filepath.Join(project,
		"nested/secret.txt"+restoreTemporarySuffix)); !os.IsNotExist(err) {
		t.Error("temporary file exists, want removed")
	}

	if err := WriteEntry(root,
		Entry{Kind: KindFile, Path: "nested/secret.txt"},
		[]byte("again\n")); err != nil {
		t.Fatalf("WriteEntry: %v", err)
	}
	information, err = os.Lstat(filepath.Join(project, "nested/secret.txt"))
	if err != nil || information.Mode().Perm() != 0o644 {
		t.Errorf("secret.txt mode = %v, %v, want 0644",
			information.Mode(), err)
	}

	if err := WriteEntry(root,
		Entry{Kind: KindLink, Path: "nested/secret.txt"},
		[]byte("elsewhere.txt")); err != nil {
		t.Fatalf("WriteEntry: %v", err)
	}
	target, err := os.Readlink(filepath.Join(project, "nested/secret.txt"))
	if err != nil || target != "elsewhere.txt" {
		t.Errorf("Readlink = %q, %v, want elsewhere.txt", target, err)
	}
}

func TestRestorePathsRestoresOnlySelectedSubtreeAndKeepsHead(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "src/a.go", "v1\n", 0o644)
	writeProjectFile(t, store, "other.txt", "keep-v1\n", 0o644)
	mustTake(t, store, "first")

	writeProjectFile(t, store, "src/a.go", "v2\n", 0o644)
	writeProjectFile(t, store, "src/extra.go", "extra\n", 0o644)
	writeProjectFile(t, store, "other.txt", "keep-v2\n", 0o644)
	second := mustTake(t, store, "second")

	// Since tree currently matches HEAD (0002), no duplicate automatic checkpoint should be created.
	result, err := store.RestoreWithOptions("0001", RestoreOptions{
		Paths: []string{"src"},
	})
	if err != nil {
		t.Fatalf("RestoreWithOptions(Paths): %v", err)
	}
	if !result.Partial {
		t.Error("Partial = false, want true")
	}
	if result.Automatic != "" {
		t.Errorf("Automatic = %q, want empty when tree matched HEAD", result.Automatic)
	}
	if got := readProject(t, store, "src/a.go"); got != "v1\n" {
		t.Errorf("src/a.go = %q, want v1", got)
	}
	if _, err := os.Lstat(filepath.Join(store.Project, "src/extra.go")); !os.IsNotExist(err) {
		t.Errorf("src/extra.go still exists: %v", err)
	}
	if got := readProject(t, store, "other.txt"); got != "keep-v2\n" {
		t.Errorf("other.txt = %q, want keep-v2", got)
	}
	if head, ok := store.Head(); !ok || head != second.ID {
		t.Errorf("Head = %q, %v, want %s", head, ok, second.ID)
	}

	if _, err := store.RestoreWithOptions("0001", RestoreOptions{
		Paths: []string{"nonexistent.go"},
	}); err == nil || !strings.Contains(err.Error(), "no path nonexistent.go") {
		t.Errorf("RestoreWithOptions(nonexistent) = %v, want missing path error", err)
	}
	if _, err := store.RestoreWithOptions("0001", RestoreOptions{
		Git:   true,
		Paths: []string{"src"},
	}); err == nil || !strings.Contains(err.Error(), "cannot combine `--git`") {
		t.Errorf("RestoreWithOptions(Git+Paths) = %v, want combination error", err)
	}
}

func TestRestoreWithoutAutomaticPropagatesGitDiffError(t *testing.T) {
	store, dir, _ := initTestRepo(t)
	mustTake(t, store, "first")

	writeProjectFile(t, store, "app.txt", "v2\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "second")
	mustTake(t, store, "second")

	// Break `.git/HEAD` by replacing it with a directory so `CaptureGitState` fails.
	headPath := filepath.Join(dir, ".git", "HEAD")
	if err := os.Remove(headPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(headPath, 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := store.RestoreWithoutAutomaticWithOptions("0001", RestoreOptions{
		Git: true,
	}); err == nil {
		t.Fatal("RestoreWithoutAutomaticWithOptions(broken git) = nil, want error")
	}
	if got := readProject(t, store, "app.txt"); got != "v2\n" {
		t.Fatalf("app.txt = %q, want v2 preserved when GitDiff fails", got)
	}
}

func TestRestoreWithoutGitSurfacesBrokenGitDriftWarning(t *testing.T) {
	store, dir, _ := initTestRepo(t)
	mustTake(t, store, "first")

	writeProjectFile(t, store, "app.txt", "v2\n", 0o644)
	mustTake(t, store, "second")

	headPath := filepath.Join(dir, ".git", "HEAD")
	if err := os.Remove(headPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(headPath, 0o755); err != nil {
		t.Fatal(err)
	}

	result, err := store.RestoreWithoutAutomaticWithOptions(
		"0001", RestoreOptions{})
	if err != nil {
		t.Fatalf("RestoreWithoutAutomaticWithOptions: %v", err)
	}
	if got := readProject(t, store, "app.txt"); got != "v1\n" {
		t.Fatalf("app.txt = %q, want v1", got)
	}
	if !strings.Contains(strings.Join(result.Warnings, "\n"),
		"cannot inspect git state") {
		t.Errorf("Warnings = %v, want git state inspection warning",
			result.Warnings)
	}
}

func TestRestoreProtectsTargetFromAutomaticPruningAtLimitOne(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "v1\n", 0o644)
	first, created, err := store.TakeWithOptions("auto v1", TakeOptions{
		Automatic:    true,
		MaxAutomatic: 1,
	})
	if err != nil || !created {
		t.Fatalf("TakeWithOptions: created=%v, err=%v", created, err)
	}

	writeProjectFile(t, store, "a.txt", "v2\n", 0o644)
	result, err := store.RestoreWithOptions(first.ID, RestoreOptions{
		MaxAutomatic: 1,
	})
	if err != nil {
		t.Fatalf("RestoreWithOptions: %v", err)
	}
	if got := readProject(t, store, "a.txt"); got != "v1\n" {
		t.Errorf("a.txt = %q, want v1", got)
	}
	if _, err := store.Manifest(first.ID); err != nil {
		t.Errorf("target checkpoint %s was pruned: %v", first.ID, err)
	}
	if result.Automatic == "" {
		t.Fatal("Automatic = empty, want pre-restore checkpoint")
	}
	if _, err := store.Manifest(result.Automatic); err != nil {
		t.Errorf("automatic checkpoint %s missing: %v", result.Automatic, err)
	}
}

func TestWriteEntryUsesExclusiveTemporaryFile(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "victim.txt", "keep\n", 0o644)
	linkProject(t, store, "target.txt"+restoreTemporarySuffix, "victim.txt")

	root, err := os.OpenRoot(store.Project)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()

	if err := WriteEntry(root,
		Entry{Kind: KindFile, Mode: 0o600, Path: "target.txt"},
		[]byte("fresh\n")); err != nil {
		t.Fatalf("WriteEntry(pre-existing temp symlink): %v", err)
	}
	if got := readProject(t, store, "victim.txt"); got != "keep\n" {
		t.Errorf("victim.txt = %q, want keep", got)
	}
	if got := readProject(t, store, "target.txt"); got != "fresh\n" {
		t.Errorf("target.txt = %q, want fresh", got)
	}

	// A non-empty directory blocks removal, so `O_EXCL` fails with `os.ErrExist`.
	writeProjectFile(t, store,
		"blocked.txt"+restoreTemporarySuffix+"/child.txt", "stay\n", 0o644)
	if err := WriteEntry(root,
		Entry{Kind: KindFile, Mode: 0o644, Path: "blocked.txt"},
		[]byte("new\n")); err == nil || !errors.Is(err, os.ErrExist) {
		t.Fatalf("WriteEntry(temp is non-empty dir) = %v, want os.ErrExist", err)
	}
	if got := readProject(t, store,
		"blocked.txt"+restoreTemporarySuffix+"/child.txt"); got != "stay\n" {
		t.Errorf("child.txt = %q, want stay", got)
	}
}
