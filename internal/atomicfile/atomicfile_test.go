package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteReplacesAndSetsTheMode(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "data")
	if err := Write(path, []byte("first"), 0o600); err != nil {
		t.Fatalf("Write: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", info.Mode().Perm())
	}
	if err := Write(path, []byte("second"), 0o640); err != nil {
		t.Fatalf("Write: %v", err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "second" {
		t.Errorf("content = %q, want second", content)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %o, want 640", info.Mode().Perm())
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("directory has %d entries, want 1", len(entries))
	}
}

func TestWriteFuncCleansUpOnError(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "data")
	if err := Write(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := WriteFunc(path, 0o600, func(file *os.File) error {
		_, _ = file.Write([]byte("partial"))
		return errors.New("boom")
	})
	if err == nil {
		t.Fatal("WriteFunc error = nil, want an error")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "original" {
		t.Errorf("content = %q, want original", content)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("directory has %d entries, want 1", len(entries))
	}
}

func TestWriteInfoReturnsFileInfo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault")
	info, err := WriteInfo(path, []byte("payload"), 0o600)
	if err != nil {
		t.Fatalf("WriteInfo: %v", err)
	}
	if info == nil {
		t.Fatal("WriteInfo returned nil FileInfo")
	}
	if info.Size() != int64(len("payload")) {
		t.Errorf("Size = %d, want %d", info.Size(), len("payload"))
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", info.Mode().Perm())
	}
}

func TestWriteStagedCommitsAndDiscards(t *testing.T) {
	directory := t.TempDir()
	destination := filepath.Join(directory, "sub", "target")
	err := WriteStaged(directory, "partial-*", 0o640,
		func(file *os.File) (string, error) {
			if _, err := file.WriteString("staged payload"); err != nil {
				return "", err
			}
			parent := filepath.Dir(destination)
			if err := os.MkdirAll(parent, 0o755); err != nil {
				return "", err
			}
			return destination, nil
		})
	if err != nil {
		t.Fatalf("WriteStaged(commit): %v", err)
	}
	content, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "staged payload" {
		t.Errorf("content = %q, want staged payload", content)
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %o, want 640", info.Mode().Perm())
	}

	err = WriteStaged(directory, "partial-*", 0o644,
		func(file *os.File) (string, error) {
			_, err := file.WriteString("discarded")
			return "", err
		})
	if err != nil {
		t.Fatalf("WriteStaged(discard): %v", err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "sub" {
		t.Errorf("leftover temp files in %s: %v", directory, entries)
	}
}

func TestWriteStagedCleansUpOnError(t *testing.T) {
	directory := t.TempDir()
	boom := errors.New("staged write failed")
	err := WriteStaged(directory, "partial-*", 0o644,
		func(file *os.File) (string, error) {
			_, _ = file.WriteString("incomplete")
			return filepath.Join(directory, "never"), boom
		})
	if !errors.Is(err, boom) {
		t.Fatalf("WriteStaged error = %v, want %v", err, boom)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("leftover entries in %s: %v", directory, entries)
	}
}

func TestWriteWithoutBarrierReplacesAndSetsTheMode(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "blob")
	if err := WriteWithoutBarrier(path, []byte("first"), 0o600); err != nil {
		t.Fatalf("WriteWithoutBarrier(first): %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", info.Mode().Perm())
	}
	if err := WriteWithoutBarrier(path, []byte("second"), 0o644); err != nil {
		t.Fatalf("WriteWithoutBarrier(second): %v", err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "second" {
		t.Errorf("content = %q, want second", content)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %o, want 644", info.Mode().Perm())
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("directory has %d entries, want 1", len(entries))
	}
}

func TestWriteStagedWithoutBarrierCommitsDiscardsAndCleansUp(t *testing.T) {
	directory := t.TempDir()
	destination := filepath.Join(directory, "sub", "target")
	err := WriteStagedWithoutBarrier(directory, "partial-*", 0o644,
		func(file *os.File) (string, error) {
			if _, err := file.WriteString("staged payload"); err != nil {
				return "", err
			}
			parent := filepath.Dir(destination)
			if err := os.MkdirAll(parent, 0o755); err != nil {
				return "", err
			}
			return destination, nil
		})
	if err != nil {
		t.Fatalf("WriteStagedWithoutBarrier(commit): %v", err)
	}
	content, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "staged payload" {
		t.Errorf("content = %q, want staged payload", content)
	}

	err = WriteStagedWithoutBarrier(directory, "partial-*", 0o644,
		func(file *os.File) (string, error) {
			_, err := file.WriteString("discarded")
			return "", err
		})
	if err != nil {
		t.Fatalf("WriteStagedWithoutBarrier(discard): %v", err)
	}

	boom := errors.New("staged write failed")
	err = WriteStagedWithoutBarrier(directory, "partial-*", 0o644,
		func(file *os.File) (string, error) {
			_, _ = file.WriteString("incomplete")
			return filepath.Join(directory, "never"), boom
		})
	if !errors.Is(err, boom) {
		t.Fatalf("WriteStagedWithoutBarrier(error) = %v, want %v", err, boom)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "sub" {
		t.Errorf("leftover entries in %s: %v", directory, entries)
	}
}

func TestWriteWithoutBarrierErrorsCleanly(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing", "blob")
	if err := WriteWithoutBarrier(missing, []byte("x"), 0o644); err == nil {
		t.Fatal("WriteWithoutBarrier(missing parent) = nil, want an error")
	}

	directory := t.TempDir()
	targetDir := filepath.Join(directory, "existing-dir")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteWithoutBarrier(targetDir, []byte("x"), 0o644); err == nil {
		t.Fatal("WriteWithoutBarrier(over dir) = nil, want an error")
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "existing-dir" {
		t.Errorf("leftover entries in %s: %v", directory, entries)
	}
}

func TestSyncDirAndCommitBatch(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "shard")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SyncDir(root); err != nil {
		t.Fatalf("SyncDir(root): %v", err)
	}
	if err := CommitBatch(root, []string{sub, sub, root}); err != nil {
		t.Fatalf("CommitBatch: %v", err)
	}
	if err := CommitBatch(root, nil); err != nil {
		t.Fatalf("CommitBatch(empty): %v", err)
	}
	missing := filepath.Join(root, "does-not-exist")
	if err := SyncDir(missing); err == nil {
		t.Fatal("SyncDir(missing) = nil, want an error")
	}
	if err := CommitBatch(missing, []string{missing}); err == nil {
		t.Fatal("CommitBatch(missing) = nil, want an error")
	}
}
