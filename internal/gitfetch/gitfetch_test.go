package gitfetch

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSwapDirectoryFreshAndReplace(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "installed", "item")

	if err := SwapDirectory(destination, 0o755, ".stage-*", func(staged string) error {
		return os.WriteFile(filepath.Join(staged, "version.txt"), []byte("v1"), 0o644)
	}); err != nil {
		t.Fatalf("SwapDirectory(fresh): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(destination, "version.txt"))
	if err != nil || string(got) != "v1" {
		t.Fatalf("version.txt = %q, %v, want v1", got, err)
	}

	if err := SwapDirectory(destination, 0o755, ".stage-*", func(staged string) error {
		return os.WriteFile(filepath.Join(staged, "version.txt"), []byte("v2"), 0o644)
	}); err != nil {
		t.Fatalf("SwapDirectory(replace): %v", err)
	}
	got, err = os.ReadFile(filepath.Join(destination, "version.txt"))
	if err != nil || string(got) != "v2" {
		t.Fatalf("version.txt = %q, %v, want v2", got, err)
	}

	if err := SwapDirectory(destination+string(os.PathSeparator), 0o755, ".stage-*",
		func(staged string) error {
			return os.WriteFile(filepath.Join(staged, "version.txt"), []byte("v3"), 0o644)
		}); err != nil {
		t.Fatalf("SwapDirectory(trailing slash): %v", err)
	}
	got, err = os.ReadFile(filepath.Join(destination, "version.txt"))
	if err != nil || string(got) != "v3" {
		t.Fatalf("version.txt = %q, %v, want v3", got, err)
	}

	wantErr := errors.New("populate failed")
	if err := SwapDirectory(destination, 0o755, ".stage-*", func(staged string) error {
		return wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("SwapDirectory(error) = %v, want %v", err, wantErr)
	}
	got, err = os.ReadFile(filepath.Join(destination, "version.txt"))
	if err != nil || string(got) != "v3" {
		t.Fatalf("existing content changed after error: %q, %v", got, err)
	}
}

func TestSwapDirectoryRollsBackOnRenameFailure(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "item")
	if err := os.MkdirAll(destination, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "keep.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Removing `staged` inside populate forces the second rename to fail after
	// `destination` moves to `retired`, exercising rollback.
	err := SwapDirectory(destination, 0o755, ".stage-*", func(staged string) error {
		return os.Remove(staged)
	})
	if err == nil {
		t.Fatal("SwapDirectory(missing staged) = nil error, want error")
	}
	got, readErr := os.ReadFile(filepath.Join(destination, "keep.txt"))
	if readErr != nil || string(got) != "ok" {
		t.Fatalf("rollback failed: keep.txt = %q, %v", got, readErr)
	}
}

func TestCopyFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	dst := filepath.Join(dir, "nested", "dst.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CopyFile(src, dst, 0o640); err != nil {
		t.Fatalf("CopyFile: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "hello" {
		t.Fatalf("dst = %q, %v", got, err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %o, want 640", info.Mode().Perm())
	}
}

func TestCloneShallow(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "file.txt")
	runGit("commit", "-m", "init")

	dest := filepath.Join(t.TempDir(), "clone")
	if err := CloneShallow(context.Background(), repo, "main", dest); err != nil {
		t.Fatalf("CloneShallow: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "file.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("cloned file = %q, %v", got, err)
	}
	if err := CloneShallow(context.Background(), repo, "no-such-branch",
		filepath.Join(t.TempDir(), "bad")); err == nil || !strings.Contains(err.Error(), "cannot clone") {
		t.Fatalf("CloneShallow(bad ref) = %v, want clone error", err)
	}
}
