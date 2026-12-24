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
