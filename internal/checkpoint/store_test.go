package checkpoint

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T, patterns ...string) *Store {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if len(patterns) == 0 {
		patterns = DefaultIgnores
	}
	store, err := Open(filepath.Join(root, "state"), project,
		NewIgnore(patterns))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return store
}

func writeProjectFile(
	t *testing.T, store *Store, relativePath, content string,
	mode os.FileMode,
) {
	t.Helper()
	absolute := filepath.Join(store.Project, relativePath)
	if err := os.MkdirAll(filepath.Dir(absolute), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", relativePath, err)
	}
	if err := os.WriteFile(absolute, []byte(content), mode); err != nil {
		t.Fatalf("WriteFile(%s): %v", relativePath, err)
	}
	if err := os.Chmod(absolute, mode); err != nil {
		t.Fatalf("Chmod(%s): %v", relativePath, err)
	}
}

func manifestPaths(manifest Manifest) []string {
	paths := make([]string, 0, len(manifest))
	for _, entry := range manifest {
		paths = append(paths, entry.Path)
	}
	return paths
}

func mustManifest(t *testing.T, store *Store, identifier string) Manifest {
	t.Helper()
	manifest, err := store.Manifest(identifier)
	if err != nil {
		t.Fatalf("Manifest(%s): %v", identifier, err)
	}
	return manifest
}

func writeSnapshotByHand(t *testing.T, store *Store, identifier string) {
	t.Helper()
	manifest := store.snapshotPath(identifier, manifestSuffix)
	if err := os.WriteFile(manifest, nil, 0o644); err != nil {
		t.Fatalf("WriteFile(%s manifest): %v", identifier, err)
	}
	metadata := store.snapshotPath(identifier, metadataSuffix)
	document := `{"time": "2026-01-01T00:00:00+00:00", "label": "", ` +
		`"entries": 0}` + "\n"
	if err := os.WriteFile(metadata, []byte(document), 0o644); err != nil {
		t.Fatalf("WriteFile(%s metadata): %v", identifier, err)
	}
}

func TestTakeListHead(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "README.md", "hello\n", 0o644)
	writeProjectFile(t, store, "src/main.go", "package main\n", 0o644)

	first := mustTake(t, store, "first")
	if first.ID != "0001" {
		t.Errorf("Take = %q, want 0001", first.ID)
	}
	if first.Entries != 3 {
		t.Errorf("Entries = %d, want 3", first.Entries)
	}
	if first.Time.IsZero() {
		t.Error("Time = zero, want the current time")
	}

	writeProjectFile(t, store, "src/main.go",
		"package main // edited\n", 0o644)
	second := mustTake(t, store, "")
	if second.ID != "0002" {
		t.Errorf("Take = %q, want 0002", second.ID)
	}

	checkpoints, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(checkpoints) != 2 || checkpoints[0].ID != "0001" ||
		checkpoints[1].ID != "0002" {
		t.Fatalf("List = %+v, want 0001 then 0002", checkpoints)
	}
	if checkpoints[0].Label != "first" || checkpoints[1].Label != "" {
		t.Errorf("labels = %q, %q, want first and empty",
			checkpoints[0].Label, checkpoints[1].Label)
	}

	head, ok := store.Head()
	if !ok || head != "0002" {
		t.Errorf("Head = %q, %v, want 0002", head, ok)
	}
	if err := store.SetHead("0001"); err != nil {
		t.Fatalf("SetHead: %v", err)
	}
	if head, ok := store.Head(); !ok || head != "0001" {
		t.Errorf("Head after SetHead = %q, %v, want 0001", head, ok)
	}

	changes := Compare(mustManifest(t, store, "0001"),
		mustManifest(t, store, "0002"))
	if changes.Count() != 1 || changes.Changed[0].After.Path != "src/main.go" {
		t.Errorf("Compare = %+v, want src/main.go changed", changes)
	}
}

func TestResolveAcceptsBothForms(t *testing.T) {
	store := newTestStore(t)
	if _, err := store.Resolve("1"); err == nil ||
		!strings.Contains(err.Error(), "no checkpoints for this project") {
		t.Errorf("Resolve on an empty store = %v, want an error", err)
	}
	writeProjectFile(t, store, "a.txt", "a\n", 0o644)
	for range 3 {
		mustTake(t, store, "")
	}
	for _, wanted := range []string{"3", "0003", " 3 "} {
		got, err := store.Resolve(wanted)
		if err != nil || got != "0003" {
			t.Errorf("Resolve(%q) = %q, %v, want 0003", wanted, got, err)
		}
	}
	_, err := store.Resolve("9")
	if err == nil || !strings.Contains(err.Error(), "0001, 0002, 0003") {
		t.Errorf("Resolve(\"9\") = %v, want an error that lists the IDs", err)
	}
}

func TestNumericOrderPastFourDigits(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "a\n", 0o644)
	for _, identifier := range []string{"0002", "0010", "9999"} {
		writeSnapshotByHand(t, store, identifier)
	}

	taken := mustTake(t, store, "past the pad")
	if taken.ID != "10000" {
		t.Errorf("Take = %q, want 10000", taken.ID)
	}
	checkpoints, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	want := []string{"0002", "0010", "9999", "10000"}
	got := make([]string, 0, len(checkpoints))
	for _, item := range checkpoints {
		got = append(got, item.ID)
	}
	if !slices.Equal(got, want) {
		t.Errorf("List = %v, want %v", got, want)
	}
	if resolved, err := store.Resolve("10000"); err != nil ||
		resolved != "10000" {
		t.Errorf("Resolve(\"10000\") = %q, %v, want 10000", resolved, err)
	}
	if err := store.Remove("9999"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := store.Resolve("9999"); err == nil {
		t.Error("Resolve(\"9999\") = nil error, want an error")
	}
	if head, ok := store.Head(); !ok || head != "10000" {
		t.Errorf("Head = %q, %v, want 10000", head, ok)
	}
}

func TestRemoveClearsHead(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "a\n", 0o644)
	mustTake(t, store, "")
	if err := store.Remove("1"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if head, ok := store.Head(); ok {
		t.Errorf("Head = %q, want none", head)
	}
	if _, err := store.Manifest("0001"); err == nil {
		t.Error("Manifest(0001) = nil error, want an error")
	}
}

func TestRenameUpdatesOnlyTheLabel(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "hello\n", 0o644)
	taken := mustTake(t, store, "original")

	identifier, err := store.Rename("1", "before refactor")
	if err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if identifier != taken.ID {
		t.Fatalf("Rename id = %q, want %q", identifier, taken.ID)
	}
	updated, err := store.Metadata(taken.ID)
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	if updated.Label != "before refactor" {
		t.Errorf("Label = %q, want before refactor", updated.Label)
	}
	if updated.Entries != taken.Entries ||
		!updated.Time.Equal(taken.Time.Truncate(time.Second)) {
		t.Errorf("Metadata changed unexpectedly: got %+v, took %+v",
			updated, taken.Metadata)
	}

	if _, err := store.Rename(taken.ID, ""); err != nil {
		t.Fatalf("Rename(clear): %v", err)
	}
	cleared, err := store.Metadata(taken.ID)
	if err != nil {
		t.Fatalf("Metadata after clear: %v", err)
	}
	if cleared.Label != "" {
		t.Errorf("Label after clear = %q, want empty", cleared.Label)
	}

	if _, err := store.Rename("99", "missing"); err == nil {
		t.Error("Rename(99) = nil, want an error")
	}
}

func TestTakeWithOptionsDeduplicatesAndRotatesAutomaticCheckpoints(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "v1\n", 0o644)

	first, created, err := store.TakeWithOptions("auto: 1", TakeOptions{
		IfChanged:    true,
		Automatic:    true,
		MaxAutomatic: 2,
	})
	if err != nil || !created || first.ID != "0001" {
		t.Fatalf("first TakeWithOptions = %+v, %v, %v", first, created, err)
	}

	dup, created, err := store.TakeWithOptions("auto: dup", TakeOptions{
		IfChanged:    true,
		Automatic:    true,
		MaxAutomatic: 2,
	})
	if err != nil || created || dup.ID != "0001" {
		t.Fatalf("duplicate TakeWithOptions = %+v, created=%v, err=%v",
			dup, created, err)
	}

	// Automatic rotation keeps 0001 once it becomes a manual checkpoint.
	if _, err := store.Rename("0001", "pinned baseline"); err != nil {
		t.Fatalf("Rename: %v", err)
	}

	for index, val := range []string{"v2\n", "v3\n", "v4\n"} {
		writeProjectFile(t, store, "a.txt", val, 0o644)
		_, created, err := store.TakeWithOptions("auto", TakeOptions{
			IfChanged:    true,
			Automatic:    true,
			MaxAutomatic: 2,
		})
		if err != nil || !created {
			t.Fatalf("step %d TakeWithOptions: created=%v, err=%v",
				index, created, err)
		}
	}

	list, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var ids []string
	for _, item := range list {
		ids = append(ids, item.ID)
	}
	want := []string{"0001", "0003", "0004"}
	if !slices.Equal(ids, want) {
		t.Fatalf("remaining checkpoints = %v, want %v", ids, want)
	}
}

func TestTakeWithOptionsProtectIDsAcceptsUnpaddedIDs(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "v1\n", 0o644)
	if _, _, err := store.TakeWithOptions("auto 1", TakeOptions{
		Automatic: true,
	}); err != nil {
		t.Fatalf("TakeWithOptions(1): %v", err)
	}
	writeProjectFile(t, store, "a.txt", "v2\n", 0o644)
	if _, _, err := store.TakeWithOptions("auto 2", TakeOptions{
		Automatic: true,
	}); err != nil {
		t.Fatalf("TakeWithOptions(2): %v", err)
	}
	writeProjectFile(t, store, "a.txt", "v3\n", 0o644)
	if _, _, err := store.TakeWithOptions("auto 3", TakeOptions{
		Automatic:    true,
		MaxAutomatic: 1,
		ProtectIDs:   []string{" 1 "},
	}); err != nil {
		t.Fatalf("TakeWithOptions(3): %v", err)
	}

	list, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var ids []string
	for _, item := range list {
		ids = append(ids, item.ID)
	}
	want := []string{"0001", "0003"}
	if !slices.Equal(ids, want) {
		t.Fatalf("remaining checkpoints = %v, want %v", ids, want)
	}
}
