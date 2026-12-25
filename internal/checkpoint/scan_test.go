package checkpoint

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestScanIgnoresAndPrunes(t *testing.T) {
	store := newTestStore(t, ".git/", "build/", "*.pyc", "docs/private")
	writeProjectFile(t, store, "keep.txt", "keep\n", 0o644)
	writeProjectFile(t, store, ".git/config", "junk\n", 0o644)
	writeProjectFile(t, store, "build/artifact.bin", "junk\n", 0o644)
	writeProjectFile(t, store, "src/build/dropped.txt", "junk\n", 0o644)
	writeProjectFile(t, store, "pkg/module.pyc", "junk\n", 0o644)
	writeProjectFile(t, store, "docs/private/secret.txt", "junk\n", 0o644)
	writeProjectFile(t, store, "docs/public.md", "public\n", 0o644)
	writeProjectFile(t, store, "nested/docs/private/kept.txt", "kept\n", 0o644)

	manifest, skipped, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(skipped) != 0 {
		t.Errorf("Scan skipped = %+v, want none", skipped)
	}
	want := []string{
		"docs", "docs/public.md", "keep.txt", "nested", "nested/docs",
		"nested/docs/private", "nested/docs/private/kept.txt", "pkg", "src",
	}
	if got := manifestPaths(manifest); !slices.Equal(got, want) {
		t.Errorf("Scan = %v, want %v", got, want)
	}
}

func TestScanSymlinksAndModes(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "run.sh", "#!/bin/sh\necho hi\n", 0o755)
	writeProjectFile(t, store, "plain.txt", "plain\n", 0o644)
	writeProjectFile(t, store, "outside/deep.txt", "deep\n", 0o644)
	if err := os.Symlink("plain.txt",
		filepath.Join(store.Project, "alias.txt")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := os.Symlink("outside",
		filepath.Join(store.Project, "shortcut")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	manifest, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	byPath := manifest.Index()
	if entry := byPath["shortcut"]; entry.Kind != KindLink {
		t.Errorf("shortcut = %q, want link", entry.Kind)
	}
	if _, descended := byPath["shortcut/deep.txt"]; descended {
		t.Error("Scan = shortcut/deep.txt, want no entries under a symlink")
	}
	if entry := byPath["run.sh"]; entry.Mode != 0o755 {
		t.Errorf("run.sh mode = %v, want 0755", entry.Mode)
	}
	if entry := byPath["alias.txt"]; entry.Kind != KindLink ||
		entry.Mode != 0 || entry.Digest == "" {
		t.Errorf("alias.txt = %+v, want a link with a digest", entry)
	}
	if byPath["outside"].Kind != KindDirectory {
		t.Errorf("outside = %q, want dir", byPath["outside"].Kind)
	}

	mustTake(t, store, "with links")
	target, err := store.Blob(byPath["alias.txt"].Digest)
	if err != nil {
		t.Fatalf("Blob: %v", err)
	}
	if string(target) != "plain.txt" {
		t.Errorf("Blob = %q, want plain.txt", target)
	}
}

func TestScanBinaryAndTextBlobs(t *testing.T) {
	store := newTestStore(t)
	binary := string([]byte{0x89, 'P', 'N', 'G', 0x00, 0x1a, 0x0a})
	writeProjectFile(t, store, "image.png", binary, 0o644)
	writeProjectFile(t, store, "notes.txt", "some text\n", 0o644)

	mustTake(t, store, "mixed")
	manifest := mustManifest(t, store, "0001").Index()
	stored, err := store.Blob(manifest["image.png"].Digest)
	if err != nil {
		t.Fatalf("Blob: %v", err)
	}
	if string(stored) != binary {
		t.Errorf("Blob = %q, want %q", stored, binary)
	}
	if IsText(stored) {
		t.Error("IsText(PNG header) = true, want false")
	}
	text, err := store.Blob(manifest["notes.txt"].Digest)
	if err != nil {
		t.Fatalf("Blob: %v", err)
	}
	if !IsText(text) {
		t.Error("IsText(text) = false, want true")
	}
}

func TestScanReportsSkipped(t *testing.T) {
	store := newTestStore(t, "*.ignored")
	writeProjectFile(t, store, "kept.txt", "kept\n", 0o644)
	pipe := filepath.Join(store.Project, "channel")
	if err := syscall.Mkfifo(pipe, 0o644); err != nil {
		t.Skipf("Mkfifo: %v", err)
	}
	if err := syscall.Mkfifo(
		filepath.Join(store.Project, "quiet.ignored"), 0o644); err != nil {
		t.Skipf("Mkfifo: %v", err)
	}

	manifest, skipped, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(skipped) != 1 || skipped[0].Path != "channel" {
		t.Fatalf("Scan skipped = %+v, want channel", skipped)
	}
	if !strings.Contains(skipped[0].Reason, "regular") {
		t.Errorf("Reason = %q, want it to name regular files",
			skipped[0].Reason)
	}
	if got := manifestPaths(manifest); !slices.Equal(
		got, []string{"kept.txt"}) {
		t.Errorf("Scan = %v, want kept.txt", got)
	}
}

func TestScanRefusesAnOversizedTree(t *testing.T) {
	store := newTestStore(t)
	huge := filepath.Join(store.Project, "huge.bin")
	handle, err := os.Create(huge)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := handle.Truncate(maximumTotalBytes + 1); err != nil {
		handle.Close()
		t.Skipf("Truncate: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	_, _, err = store.Scan()
	if err == nil || !strings.Contains(err.Error(), "2GB") {
		t.Errorf("Scan = %v, want a 2GB error", err)
	}
}

func TestScanRefusesTooManyEntries(t *testing.T) {
	state := &scanState{store: newTestStore(t), entries: Manifest{}}
	for count := range maximumEntryCount {
		if err := state.append(Entry{Kind: KindFile}); err != nil {
			t.Fatalf("append(entry %d) = %v, want nil", count, err)
		}
	}
	err := state.append(Entry{Kind: KindFile})
	if err == nil || !strings.Contains(err.Error(), "100000 entries") {
		t.Errorf("append past the limit = %v, want an error", err)
	}
}

func TestScanSkipsLineBreakNames(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a\ndir\t0\t\t..", "x\n", 0o644)
	writeProjectFile(t, store, "b\r.txt", "x\n", 0o644)
	manifest, skipped, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(manifest) != 0 {
		t.Errorf("Scan = %+v, want no entries", manifest)
	}
	if len(skipped) != 2 {
		t.Errorf("Scan skipped = %+v, want both names", skipped)
	}
}

func TestTakeReportsSkippedFiles(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "line\nbreak", "x", 0o644)
	taken := mustTake(t, store, "")
	if len(taken.Skipped) != 1 || taken.Skipped[0].Path != "line\nbreak" {
		t.Errorf("Take().Skipped = %v, want [line\\nbreak]", taken.Skipped)
	}
}

func TestTakeDoesNotOpenFIFO(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "pipe", "x", 0o644)
	manifest, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	pipe := filepath.Join(store.Project, "pipe")
	if err := os.Remove(pipe); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := unix.Mkfifo(pipe, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	taken := mustTake(t, store, "")
	if len(taken.Skipped) != 1 || taken.Skipped[0].Path != "pipe" {
		t.Errorf("Take().Skipped = %v, want [pipe]", taken.Skipped)
	}
	project, err := store.openProject()
	if err != nil {
		t.Fatalf("openProject: %v", err)
	}
	defer project.Close()
	if _, err := hashFile(project, "pipe"); err == nil {
		t.Errorf("hashFile(pipe) = nil error, want an error")
	}
	if _, _, err := store.hashAndStoreRegularFile(
		project, manifest[0].Path); err == nil {
		t.Errorf("hashAndStoreRegularFile(pipe) = nil error, want an error")
	}
}
