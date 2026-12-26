package checkpoint

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func buildUnifiedFixture(
	t *testing.T, store *Store, withBinary bool, record func(),
) {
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
		"index " + shortDigest("a\nb\nc\n") + ".." +
			shortDigest("a\nB\nc\n") + " 100644",
		"--- a/keep.txt",
		"+++ b/keep.txt",
		"@@ -1,3 +1,3 @@",
		" a",
		"-b",
		"+B",
		" c",
		"diff --git a/link b/link",
		"index " + shortDigest("keep.txt") + ".." +
			shortDigest("other.txt") + " 120000",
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
		"index " + shortDigest("a\nb") + ".." + shortDigest("a\nc") +
			" 100644",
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
		t.Errorf("WriteUnifiedBetween =\n%s\nwant:\n%s",
			output.String(), want)
	}
	wantNotes := "9 path(s) changed since checkpoint 0001\n" +
		"directory added: newdir\n"
	if notes.String() != wantNotes {
		t.Errorf("WriteUnifiedBetween notes =\n%s\nwant:\n%s",
			notes.String(), wantNotes)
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
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.invalid",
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

func TestWriteUnifiedReportsReadErrorsInsteadOfBinaryDiff(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "before\n", 0o644)
	mustTake(t, store, "before")
	writeProjectFile(t, store, "a.txt", "after\n", 0o644)

	manifest := mustManifest(t, store, "0001").Index()
	if err := os.Remove(
		mustBlobPath(t, store, manifest["a.txt"].Digest)); err != nil {
		t.Fatal(err)
	}
	identifier, changes := runDiff(t, store, "")
	fifoPath := filepath.Join(store.Project, "pipe.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	changes.Added = append(changes.Added, Entry{
		Path: "pipe.fifo", Kind: KindFile, Mode: 0o600,
	})

	var stream, notes bytes.Buffer
	err := WriteUnifiedBetween(
		&stream, &notes, store, identifier, "", changes)
	if err == nil {
		t.Fatal("WriteUnifiedBetween = nil, want read errors")
	}
	if !strings.Contains(err.Error(), "a.txt") ||
		!strings.Contains(err.Error(), "pipe.fifo") {
		t.Errorf("err = %v, want both a.txt and pipe.fifo", err)
	}
	if strings.Contains(stream.String(), "Binary files") {
		t.Errorf("stream emitted binary diff on read error:\n%s",
			stream.String())
	}
}

func TestWriteUnifiedKindChangesApplyWithGit(t *testing.T) {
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
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		return command
	}

	writeProjectFile(t, store, "f2l", "file body\n", 0o644)
	linkProject(t, store, "l2f", "oldtarget")
	writeProjectFile(t, store, "f2d", "was file\n", 0o644)
	mkdirProject(t, store, "d2f")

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

	removeProject(t, store, "f2l")
	linkProject(t, store, "f2l", "target.txt")
	removeProject(t, store, "l2f")
	writeProjectFile(t, store, "l2f", "new body\n", 0o644)
	removeProject(t, store, "f2d")
	mkdirProject(t, store, "f2d")
	removeProject(t, store, "d2f")
	writeProjectFile(t, store, "d2f", "now file\n", 0o644)

	identifier, changes := runDiff(t, store, "")
	var stream, notes bytes.Buffer
	if err := WriteUnifiedBetween(
		&stream, &notes, store, identifier, "", changes); err != nil {
		t.Fatalf("WriteUnifiedBetween: %v", err)
	}
	patch := stream.String()
	for _, want := range []string{
		"diff --git a/d2f b/d2f\nnew file mode 100644\n",
		"diff --git a/f2d b/f2d\ndeleted file mode 100644\n",
		"diff --git a/f2l b/f2l\ndeleted file mode 100644\n",
		"diff --git a/f2l b/f2l\nnew file mode 120000\n",
		"diff --git a/l2f b/l2f\ndeleted file mode 120000\n",
		"diff --git a/l2f b/l2f\nnew file mode 100644\n",
	} {
		if !strings.Contains(patch, want) {
			t.Errorf("patch missing %q:\n%s", want, patch)
		}
	}
	if strings.Contains(patch, "old mode 100644\nnew mode 120000") ||
		strings.Contains(patch, "old mode 120000\nnew mode 100644") {
		t.Errorf("patch merged type change into one block:\n%s", patch)
	}
	if !strings.Contains(notes.String(), "directory removed: d2f\n") ||
		!strings.Contains(notes.String(), "directory added: f2d\n") {
		t.Errorf("notes = %q, want directory notes for d2f and f2d",
			notes.String())
	}

	check := git("apply", "--check", "--cached")
	check.Stdin = bytes.NewReader(stream.Bytes())
	if output, err := check.CombinedOutput(); err != nil {
		t.Errorf("git apply --check = %v\n%s\n\n%s", err, output, patch)
	}
}
