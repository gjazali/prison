package checkpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func linkProject(t *testing.T, store *Store, relativePath, target string) {
	t.Helper()
	absolute := filepath.Join(store.Project, relativePath)
	if err := os.MkdirAll(filepath.Dir(absolute), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", relativePath, err)
	}
	if err := os.Symlink(target, absolute); err != nil {
		t.Fatalf("Symlink(%s): %v", relativePath, err)
	}
}

func mkdirProject(t *testing.T, store *Store, relativePath string) {
	t.Helper()
	absolute := filepath.Join(store.Project, relativePath)
	if err := os.MkdirAll(absolute, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", relativePath, err)
	}
}

func removeProject(t *testing.T, store *Store, relativePath string) {
	t.Helper()
	absolute := filepath.Join(store.Project, relativePath)
	if err := os.RemoveAll(absolute); err != nil {
		t.Fatalf("RemoveAll(%s): %v", relativePath, err)
	}
}

func chmodProject(
	t *testing.T, store *Store, relativePath string, mode os.FileMode,
) {
	t.Helper()
	absolute := filepath.Join(store.Project, relativePath)
	if err := os.Chmod(absolute, mode); err != nil {
		t.Fatalf("Chmod(%s): %v", relativePath, err)
	}
}

func readProject(t *testing.T, store *Store, relativePath string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(store.Project, relativePath))
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", relativePath, err)
	}
	return string(data)
}

func mustTake(t *testing.T, store *Store, label string) Checkpoint {
	t.Helper()
	taken, _, err := store.TakeWithOptions(label, TakeOptions{})
	if err != nil {
		t.Fatalf("TakeWithOptions: %v", err)
	}
	return taken
}

func shortDigest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])[:7]
}

func runDiff(t *testing.T, store *Store, wanted string) (string, Changes) {
	t.Helper()
	identifier, err := store.DiffTarget(wanted)
	if err != nil {
		t.Fatalf("DiffTarget: %v", err)
	}
	changes, _, _, _, err := store.Diff(wanted)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	return identifier, changes
}

func TestWriteReportRowsAndNotes(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "gone.bin", "\x00\x01", 0o644)
	writeProjectFile(t, store, "gone.txt", "bye\n", 0o644)
	mkdirProject(t, store, "gonedir")
	linkProject(t, store, "gonelink", "gone.txt")
	writeProjectFile(t, store, "image.bin", "\x89PNG\x00", 0o644)
	writeProjectFile(t, store, "kind.txt", "was a file\n", 0o644)
	linkProject(t, store, "link", "plain.txt")
	writeProjectFile(t, store, "plain.txt", "one\ntwo\nthree\n", 0o644)
	writeProjectFile(t, store, "run.sh", "#!/bin/sh\n", 0o755)
	writeProjectFile(t, store, "script.sh", "#!/bin/sh\n", 0o644)
	mustTake(t, store, "before")

	for _, path := range []string{"gone.bin", "gone.txt", "gonedir",
		"gonelink", "kind.txt", "link"} {
		removeProject(t, store, path)
	}
	writeProjectFile(t, store, "image.bin", "\x89PNG\x01", 0o644)
	mkdirProject(t, store, "kind.txt")
	linkProject(t, store, "link", "other.txt")
	writeProjectFile(t, store, "plain.txt", "one\n2\nthree\n", 0o644)
	chmodProject(t, store, "run.sh", 0o644)
	chmodProject(t, store, "script.sh", 0o755)
	writeProjectFile(t, store, "new.bin", "\x00\x02", 0o644)
	writeProjectFile(t, store, "new.sh", "#!/bin/sh\n", 0o755)
	writeProjectFile(t, store, "new.txt", "hi\n", 0o644)
	mkdirProject(t, store, "newdir")
	linkProject(t, store, "newlink", "plain.txt")

	identifier, changes := runDiff(t, store, "")
	var output bytes.Buffer
	summary, err := WriteReport(&output, store, identifier, changes,
		ReportOptions{})
	if err != nil {
		t.Fatalf("WriteReport: %v", err)
	}
	if summary.Withheld != 0 {
		t.Errorf("Withheld = %d, want 0", summary.Withheld)
	}
	want := strings.Join([]string{
		"15 path(s) changed since checkpoint 0001.",
		"",
		"  added          new.bin (binary)",
		"  added          new.sh (executable)",
		"  added          new.txt",
		"  added          newdir/",
		"  added          newlink (symlink)",
		"  removed        gone.bin (binary)",
		"  removed        gone.txt",
		"  removed        gonedir/",
		"  removed        gonelink (symlink)",
		"  changed        image.bin",
		"    (binary file, contents differ)",
		"  changed        kind.txt (file became dir)",
		"  changed        link",
		"    (symlink: plain.txt -> other.txt)",
		"  changed        plain.txt",
		"    @@ -1,3 +1,3 @@",
		"     one",
		"    -two",
		"    +2",
		"     three",
		"  changed        run.sh (no longer executable)",
		"  changed        script.sh (became executable)",
		"",
	}, "\n")
	if output.String() != want {
		t.Errorf("WriteReport =\n%s\nwant:\n%s", output.String(), want)
	}
}

func TestDiffTargetFallsBack(t *testing.T) {
	store := newTestStore(t)
	if _, err := store.DiffTarget(""); err == nil ||
		!strings.Contains(err.Error(), "no checkpoints for this project") {
		t.Errorf("DiffTarget on an empty store = %v, want an error", err)
	}
	writeProjectFile(t, store, "a.txt", "a\n", 0o644)
	mustTake(t, store, "")
	mustTake(t, store, "")
	if got, err := store.DiffTarget(""); err != nil || got != "0002" {
		t.Errorf("DiffTarget with HEAD on 0002 = %q, %v, want 0002", got, err)
	}
	if err := store.clearHead(); err != nil {
		t.Fatalf("clearHead: %v", err)
	}
	if got, err := store.DiffTarget(""); err != nil || got != "0002" {
		t.Errorf("DiffTarget without HEAD = %q, %v, want 0002", got, err)
	}
	if got, err := store.DiffTarget("1"); err != nil || got != "0001" {
		t.Errorf("DiffTarget(\"1\") = %q, %v, want 0001", got, err)
	}
}

func TestWriteReportCaps(t *testing.T) {
	store := newTestStore(t)
	var before, after strings.Builder
	for number := range 100 {
		fmt.Fprintf(&before, "line %d\n", number)
		fmt.Fprintf(&after, "LINE %d\n", number)
	}
	for index := range 8 {
		writeProjectFile(t, store, fmt.Sprintf("c%d.txt", index),
			before.String(), 0o644)
	}
	mustTake(t, store, "before")
	for index := range 8 {
		writeProjectFile(t, store, fmt.Sprintf("c%d.txt", index),
			after.String(), 0o644)
	}
	identifier, changes := runDiff(t, store, "")

	var capped bytes.Buffer
	summary, err := WriteReport(&capped, store, identifier, changes,
		ReportOptions{})
	if err != nil {
		t.Fatalf("WriteReport: %v", err)
	}
	if summary.Withheld != 1 {
		t.Errorf("Withheld = %d, want 1", summary.Withheld)
	}
	text := capped.String()
	if got := strings.Count(text, "    ... 141 more lines\n"); got != 7 {
		t.Errorf("WriteReport cut %d files, want 7", got)
	}
	if !strings.HasSuffix(text, "  changed        c7.txt\n\n"+
		"1 more changed path(s) not shown.\n") {
		t.Errorf("WriteReport has the wrong tail:\n%s", text)
	}
	bodyLines := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "    ") {
			bodyLines++
		}
	}
	if bodyLines != 7*(maximumDiffLinesPerFile+1) {
		t.Errorf("WriteReport body lines = %d, want %d",
			bodyLines, 7*(maximumDiffLinesPerFile+1))
	}

	var full bytes.Buffer
	fullSummary, err := WriteReport(&full, store, identifier, changes,
		ReportOptions{Full: true})
	if err != nil {
		t.Fatalf("WriteReport: %v", err)
	}
	if fullSummary.Withheld != 0 {
		t.Errorf("Withheld with Full = %d, want 0", fullSummary.Withheld)
	}
	text = full.String()
	if strings.Contains(text, "more lines") ||
		strings.Contains(text, "more changed path") {
		t.Errorf("WriteReport with Full = a cap note, want none:\n%s", text)
	}
	if got := strings.Count(text, "    @@ -1,100 +1,100 @@\n"); got != 8 {
		t.Errorf("WriteReport with Full = %d bodies, want 8", got)
	}
}

func TestDiffBetweenAndFilterChanges(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "one\n", 0o644)
	writeProjectFile(t, store, "sub/b.txt", "b1\n", 0o644)
	mustTake(t, store, "c1")

	writeProjectFile(t, store, "a.txt", "two\n", 0o644)
	writeProjectFile(t, store, "sub/b.txt", "b2\n", 0o644)
	writeProjectFile(t, store, "added.sh", "#!/bin/sh\n", 0o755)
	mustTake(t, store, "c2")

	// Live working tree edits make sure that `DiffBetween` reads stored blobs.
	writeProjectFile(t, store, "a.txt", "live-three\n", 0o644)
	removeProject(t, store, "added.sh")

	fromID, toID, changes, _, _, err := store.DiffBetween("1", "2")
	if err != nil {
		t.Fatalf("DiffBetween: %v", err)
	}
	if fromID != "0001" || toID != "0002" || changes.Count() != 3 {
		t.Fatalf("DiffBetween = %s..%s (%d changes), want 0001..0002 (3)",
			fromID, toID, changes.Count())
	}

	filtered := FilterChanges(changes, []string{"sub"})
	if filtered.Count() != 1 || filtered.Changed[0].After.Path != "sub/b.txt" {
		t.Fatalf("FilterChanges = %+v, want only sub/b.txt", filtered)
	}

	var report bytes.Buffer
	if _, err := WriteReport(&report, store, fromID, changes, ReportOptions{
		TargetID: toID,
	}); err != nil {
		t.Fatalf("WriteReport(TargetID): %v", err)
	}
	text := report.String()
	if !strings.Contains(text,
		"3 path(s) changed between checkpoint 0001 and checkpoint 0002.") ||
		!strings.Contains(text, "added.sh (executable)") ||
		!strings.Contains(text, "+two") ||
		strings.Contains(text, "live-three") ||
		strings.Contains(text, "Run `prison checkpoint`") {
		t.Errorf("unexpected checkpoint-to-checkpoint report:\n%s", text)
	}

	var unified, notes bytes.Buffer
	if err := WriteUnifiedBetween(
		&unified, &notes, store, fromID, toID, filtered); err != nil {
		t.Fatalf("WriteUnifiedBetween: %v", err)
	}
	if !strings.Contains(notes.String(),
		"1 path(s) changed between checkpoint 0001 and checkpoint 0002") ||
		!strings.Contains(unified.String(), "+b2") {
		t.Errorf("unexpected unified output:\nnotes=%s\nunified=%s",
			notes.String(), unified.String())
	}
}

func TestWriteReportConfinementRejectsEscapingSymlinkAndFIFO(t *testing.T) {
	store := newTestStore(t)
	outside := filepath.Join(t.TempDir(), "host-secret.txt")
	if err := os.WriteFile(
		outside, []byte("HOST_SECRET_VALUE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, store, "file.txt", "before\n", 0o644)
	mustTake(t, store, "base")

	removeProject(t, store, "file.txt")
	if err := os.Symlink(
		outside, filepath.Join(store.Project, "file.txt")); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(store.Project, "added.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}

	changes := Changes{
		Added: []Entry{{Path: "added.fifo", Kind: KindFile, Mode: 0o600}},
		Changed: []ChangedEntry{{
			Before: Entry{Path: "file.txt", Kind: KindFile, Mode: 0o644},
			After:  Entry{Path: "file.txt", Kind: KindFile, Mode: 0o644},
		}},
	}

	var report bytes.Buffer
	if _, err := WriteReport(
		&report, store, "0001", changes, ReportOptions{}); err != nil {
		t.Fatalf("WriteReport: %v", err)
	}
	if strings.Contains(report.String(), "HOST_SECRET_VALUE") {
		t.Fatalf("WriteReport leaked outside symlink target:\n%s",
			report.String())
	}

	var unified, notes bytes.Buffer
	if err := WriteUnifiedBetween(
		&unified, &notes, store, "0001", "", changes); err == nil {
		t.Fatal("WriteUnifiedBetween(symlink and fifo) = nil, want error")
	}
	if strings.Contains(unified.String(), "HOST_SECRET_VALUE") {
		t.Fatalf("WriteUnifiedBetween leaked outside symlink target:\n%s",
			unified.String())
	}
	if strings.Contains(unified.String(), "Binary files") {
		t.Fatalf("WriteUnifiedBetween printed binary diff on read error:\n%s",
			unified.String())
	}
}
