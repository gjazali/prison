package flock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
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

func TestLockSharedAndExclusiveContext(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "lease.lock")
	release1, err := LockShared(lockPath)
	if err != nil {
		t.Fatalf("LockShared 1: %v", err)
	}
	release2, err := LockShared(lockPath)
	if err != nil {
		release1()
		t.Fatalf("LockShared 2: %v", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := LockExclusiveContext(canceled, lockPath, 5*time.Millisecond); !errors.Is(err, context.Canceled) {
		release2()
		release1()
		t.Fatalf("LockExclusiveContext(canceled) = %v, want context.Canceled", err)
	}

	acquired := make(chan func(), 1)
	errCh := make(chan error, 1)
	go func() {
		unlock, err := LockExclusiveContext(context.Background(), lockPath, 5*time.Millisecond)
		if err != nil {
			errCh <- err
			return
		}
		acquired <- unlock
	}()

	release1()
	release2()
	select {
	case err := <-errCh:
		t.Fatalf("LockExclusiveContext failed: %v", err)
	case unlock := <-acquired:
		unlock()
	case <-time.After(2 * time.Second):
		t.Fatal("LockExclusiveContext did not unblock after shared locks closed")
	}
}
