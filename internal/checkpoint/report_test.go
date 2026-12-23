package checkpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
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
	t *testing.T, store *Store, relativePath string, mode os.FileMode) {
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
	if err := WriteReport(&output, store, identifier, changes,
		ReportOptions{}); err != nil {
		t.Fatalf("WriteReport: %v", err)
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
		"Run `prison checkpoint` to save these changes.",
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
	if err := WriteReport(&capped, store, identifier, changes,
		ReportOptions{}); err != nil {
		t.Fatalf("WriteReport: %v", err)
	}
	text := capped.String()
	if got := strings.Count(text, "    ... 141 more lines\n"); got != 7 {
		t.Errorf("WriteReport cut %d files, want 7", got)
	}
	if !strings.Contains(text, "  changed        c7.txt\n\n"+
		"1 more changed path(s) not shown.\n"+
		"Run `prison checkpoint diff --full` to see all changes.\n\n"+
		"Run `prison checkpoint` to save these changes.\n") {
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
	if err := WriteReport(&full, store, identifier, changes,
		ReportOptions{Full: true}); err != nil {
		t.Fatalf("WriteReport: %v", err)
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

func buildUnifiedFixture(
	t *testing.T, store *Store, withBinary bool, record func()) {
	t.Helper()
	writeProjectFile(t, store, "keep.txt", "a\nb\nc\n", 0o644)
	writeProjectFile(t, store, "gone.txt", "bye\n", 0o644)
	writeProjectFile(t, store, "mode.sh", "#!/bin/sh\n", 0o644)
	writeProjectFile(t, store, "tail.txt", "a\nb", 0o644)
	linkProject(t, store, "link", "keep.txt")
	if withBinary {
		writeProjectFile(t, store, "bin.dat", "\x00\x01", 0o644)
	}
	record()
	writeProjectFile(t, store, "keep.txt", "a\nB\nc\n", 0o644)
	removeProject(t, store, "gone.txt")
	chmodProject(t, store, "mode.sh", 0o755)
	writeProjectFile(t, store, "tail.txt", "a\nc", 0o644)
	removeProject(t, store, "link")
	linkProject(t, store, "link", "other.txt")
	if withBinary {
		writeProjectFile(t, store, "bin.dat", "\x00\x02", 0o644)
	}
	writeProjectFile(t, store, "new.txt", "new\n", 0o644)
	mkdirProject(t, store, "newdir")
	linkProject(t, store, "newlink", "keep.txt")
}

func TestWriteUnifiedStream(t *testing.T) {
	store := newTestStore(t)
	buildUnifiedFixture(t, store, true, func() {
		mustTake(t, store, "before")
	})
	identifier, changes := runDiff(t, store, "")
	var output, notes bytes.Buffer
	if err := WriteUnifiedBetween(&output, &notes, store, identifier, "",
		changes); err != nil {
		t.Fatalf("WriteUnifiedBetween: %v", err)
	}

	want := strings.Join([]string{
		"diff --git a/new.txt b/new.txt",
		"new file mode 100644",
		"index 0000000.." + shortDigest("new\n"),
		"--- /dev/null",
		"+++ b/new.txt",
		"@@ -0,0 +1 @@",
		"+new",
		"diff --git a/newlink b/newlink",
		"new file mode 120000",
		"index 0000000.." + shortDigest("keep.txt"),
		"--- /dev/null",
		"+++ b/newlink",
		"@@ -0,0 +1 @@",
		"+keep.txt",
		`\ No newline at end of file`,
		"diff --git a/gone.txt b/gone.txt",
		"deleted file mode 100644",
		"index " + shortDigest("bye\n") + "..0000000",
		"--- a/gone.txt",
		"+++ /dev/null",
		"@@ -1 +0,0 @@",
		"-bye",
		"diff --git a/bin.dat b/bin.dat",
		"index " + shortDigest("\x00\x01") + ".." + shortDigest("\x00\x02") +
			" 100644",
		"Binary files a/bin.dat and b/bin.dat differ",
		"diff --git a/keep.txt b/keep.txt",
		"index " + shortDigest("a\nb\nc\n") + ".." + shortDigest("a\nB\nc\n") +
			" 100644",
		"--- a/keep.txt",
		"+++ b/keep.txt",
		"@@ -1,3 +1,3 @@",
		" a",
		"-b",
		"+B",
		" c",
		"diff --git a/link b/link",
		"index " + shortDigest("keep.txt") + ".." + shortDigest("other.txt") +
			" 120000",
		"--- a/link",
		"+++ b/link",
		"@@ -1 +1 @@",
		"-keep.txt",
		`\ No newline at end of file`,
		"+other.txt",
		`\ No newline at end of file`,
		"diff --git a/mode.sh b/mode.sh",
		"old mode 100644",
		"new mode 100755",
		"index " + shortDigest("#!/bin/sh\n") + ".." +
			shortDigest("#!/bin/sh\n"),
		"diff --git a/tail.txt b/tail.txt",
		"index " + shortDigest("a\nb") + ".." + shortDigest("a\nc") + " 100644",
		"--- a/tail.txt",
		"+++ b/tail.txt",
		"@@ -1,2 +1,2 @@",
		" a",
		"-b",
		`\ No newline at end of file`,
		"+c",
		`\ No newline at end of file`,
		"",
	}, "\n")
	if output.String() != want {
		t.Errorf("WriteUnifiedBetween =\n%s\nwant:\n%s", output.String(), want)
	}
	wantNotes := "9 path(s) changed since checkpoint 0001\n" +
		"directory added: newdir\n"
	if notes.String() != wantNotes {
		t.Errorf("WriteUnifiedBetween notes =\n%s\nwant:\n%s", notes.String(), wantNotes)
	}
}

func TestUnifiedStreamAppliesWithGit(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH")
	}
	store := newTestStore(t)
	home := t.TempDir()
	git := func(arguments ...string) *exec.Cmd {
		command := exec.Command(gitPath, arguments...)
		command.Dir = store.Project
		command.Env = append(os.Environ(),
			"HOME="+home,
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		return command
	}
	buildUnifiedFixture(t, store, false, func() {
		for _, arguments := range [][]string{
			{"init", "-q"},
			{"add", "-A"},
			{"commit", "-q", "-m", "before"},
		} {
			if output, err := git(arguments...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", arguments, err, output)
			}
		}
		mustTake(t, store, "before")
	})

	identifier, changes := runDiff(t, store, "")
	var stream, notes bytes.Buffer
	if err := WriteUnifiedBetween(&stream, &notes, store, identifier, "",
		changes); err != nil {
		t.Fatalf("WriteUnifiedBetween: %v", err)
	}
	check := git("apply", "--check", "--cached")
	check.Stdin = bytes.NewReader(stream.Bytes())
	if output, err := check.CombinedOutput(); err != nil {
		t.Errorf("git apply --check = %v\n%s\n\n%s",
			err, output, stream.String())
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

	// Further mutate the live working tree to prove DiffBetween reads stored blobs, not disk.
	writeProjectFile(t, store, "a.txt", "live-three\n", 0o644)
	removeProject(t, store, "added.sh")

	fromID, toID, changes, _, _, err := store.DiffBetween("1", "2")
	if err != nil {
		t.Fatalf("DiffBetween: %v", err)
	}
	if fromID != "0001" || toID != "0002" || changes.Count() != 3 {
		t.Fatalf("DiffBetween = %s..%s (%d changes), want 0001..0002 (3)", fromID, toID, changes.Count())
	}

	filtered := FilterChanges(changes, []string{"sub"})
	if filtered.Count() != 1 || filtered.Changed[0].After.Path != "sub/b.txt" {
		t.Fatalf("FilterChanges = %+v, want only sub/b.txt", filtered)
	}

	var report bytes.Buffer
	if err := WriteReport(&report, store, fromID, changes, ReportOptions{
		TargetID: toID,
	}); err != nil {
		t.Fatalf("WriteReport(TargetID): %v", err)
	}
	text := report.String()
	if !strings.Contains(text, "3 path(s) changed between checkpoint 0001 and checkpoint 0002.") ||
		!strings.Contains(text, "added.sh (executable)") ||
		!strings.Contains(text, "+two") ||
		strings.Contains(text, "live-three") ||
		strings.Contains(text, "Run `prison checkpoint`") {
		t.Errorf("unexpected checkpoint-to-checkpoint report:\n%s", text)
	}

	var unified, notes bytes.Buffer
	if err := WriteUnifiedBetween(&unified, &notes, store, fromID, toID, filtered); err != nil {
		t.Fatalf("WriteUnifiedBetween: %v", err)
	}
	if !strings.Contains(notes.String(), "1 path(s) changed between checkpoint 0001 and checkpoint 0002") ||
		!strings.Contains(unified.String(), "+b2") {
		t.Errorf("unexpected unified output:\nnotes=%s\nunified=%s", notes.String(), unified.String())
	}
}

func TestWriteReportConfinementRejectsEscapingSymlinkAndFIFO(t *testing.T) {
	store := newTestStore(t)
	outside := filepath.Join(t.TempDir(), "host-secret.txt")
	if err := os.WriteFile(outside, []byte("HOST_SECRET_VALUE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, store, "file.txt", "before\n", 0o644)
	mustTake(t, store, "base")

	// Replace file.txt with an outside symlink and plant a FIFO to verify
	// report generation neither escapes the project root nor blocks.
	removeProject(t, store, "file.txt")
	if err := os.Symlink(outside, filepath.Join(store.Project, "file.txt")); err != nil {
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
	if err := WriteReport(&report, store, "0001", changes, ReportOptions{}); err != nil {
		t.Fatalf("WriteReport: %v", err)
	}
	if strings.Contains(report.String(), "HOST_SECRET_VALUE") {
		t.Fatalf("WriteReport leaked outside symlink target:\n%s", report.String())
	}

	var unified, notes bytes.Buffer
	if err := WriteUnifiedBetween(&unified, &notes, store, "0001", "", changes); err != nil {
		t.Fatalf("WriteUnifiedBetween: %v", err)
	}
	if strings.Contains(unified.String(), "HOST_SECRET_VALUE") {
		t.Fatalf("WriteUnifiedBetween leaked outside symlink target:\n%s", unified.String())
	}
}
