//go:build linux

package procrun

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestRegisterClaimsAnEarlyExit(t *testing.T) {
	runner := &Runner{}
	runner.deliverExit(4242, 7)
	if code := <-runner.register(4242); code != 7 {
		t.Errorf("register(4242) = %d, want 7", code)
	}
	later := runner.register(4343)
	runner.deliverExit(4343, 3)
	if code := <-later; code != 3 {
		t.Errorf("register(4343) = %d, want 3", code)
	}
	runner.ownedLock.Lock()
	left := len(runner.owned) + len(runner.unclaimed)
	runner.ownedLock.Unlock()
	if left != 0 {
		t.Errorf("entries left = %d, want 0", left)
	}
}

func TestReapChildrenCollectsOwnedAndMainExit(t *testing.T) {
	runner := &Runner{}
	cmd := exec.Command("sh", "-c", "exit 5")
	exited, err := runner.StartOwned(cmd)
	if err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	deadline := time.Now().Add(3 * time.Second)
	var mainCode int
	var mainDone bool
	for !mainDone && time.Now().Before(deadline) {
		mainCode, mainDone = runner.ReapChildren(pid)
		if !mainDone {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !mainDone || mainCode != 5 {
		t.Fatalf("ReapChildren() = %d, %v, want 5, true", mainCode, mainDone)
	}
	if got := <-exited; got != 5 {
		t.Fatalf("owned exit channel = %d, want 5", got)
	}
}

func TestEnsureOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	current := Identity{UID: os.Getuid(), GID: os.Getgid()}
	if err := EnsureOwner(path, current); err != nil {
		t.Fatalf("EnsureOwner(current) = %v, want nil", err)
	}
	if err := EnsureOwner(filepath.Join(t.TempDir(), "missing"),
		current); err == nil {
		t.Fatal("EnsureOwner(missing) = nil, want error")
	}
}
