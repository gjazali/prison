package flock

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLockAndLockDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "locked")
	unlock, err := LockDir(dir, 0o700)
	if err != nil {
		t.Fatalf("LockDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".lock")); err != nil {
		unlock()
		t.Fatalf("stat .lock: %v", err)
	}
	unlock()

	// Acquiring the same lock again after release succeeds.
	unlock2, err := Lock(filepath.Join(dir, ".lock"))
	if err != nil {
		t.Fatalf("second Lock: %v", err)
	}
	unlock2()
}
