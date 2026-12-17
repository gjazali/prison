package vmstore

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMemoryMiB(t *testing.T) {
	valid := map[string]int{
		"":     2048,
		"512M": 512,
		"512m": 512,
		"8G":   8192,
		"2gb":  2048,
		"1T":   1024 * 1024,
		"1TB":  1024 * 1024,
	}
	for size, want := range valid {
		got, err := ParseMemoryMiB(size, 2048)
		if err != nil || got != want {
			t.Errorf("ParseMemoryMiB(%q) = %d, %v, want %d", size, got, err, want)
		}
	}
	invalid := []string{"G", "M", "B", "GB", "12", "-1G", "0G", "1.5G", "512GM", "10GG", "4MGB"}
	for _, size := range invalid {
		if got, err := ParseMemoryMiB(size, 2048); err == nil {
			t.Errorf("ParseMemoryMiB(%q) = %d, nil error, want error", size, got)
		}
	}
}

func TestReadLogTail(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "console.log")
	if got := ReadLogTail(logPath, 5); got != "" {
		t.Fatalf("missing log = %q, want empty", got)
	}
	if err := os.WriteFile(logPath, []byte("a\nb\nc\nd\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := ReadLogTail(logPath, 2)
	want := ":\n  c\n  d"
	if got != want {
		t.Fatalf("ReadLogTail = %q, want %q", got, want)
	}
}

func TestAllocatedBytesDeduplicatesHardlinks(t *testing.T) {
	dir := t.TempDir()
	blobA := filepath.Join(dir, "a.blob")
	blobB := filepath.Join(dir, "b.blob")
	if err := os.WriteFile(blobA, bytes.Repeat([]byte("x"), 64*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	before := AllocatedBytes(dir)
	if err := os.Link(blobA, blobB); err != nil {
		t.Fatal(err)
	}
	after := AllocatedBytes(dir)
	if after != before {
		t.Fatalf("AllocatedBytes doubled hardlinked blob: before=%d after=%d", before, after)
	}
}

func TestUnpackGzip(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write([]byte("kernel-image-bytes")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "nested", "Image")
	if err := UnpackGzip(&compressed, target, 0o700, 0o644); err != nil {
		t.Fatalf("UnpackGzip: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "kernel-image-bytes" {
		t.Fatalf("unpacked = %q", got)
	}
	if err := UnpackGzip(strings.NewReader("not-gzip"), target, 0o700, 0o644); err == nil {
		t.Fatal("UnpackGzip(invalid) = nil, want error")
	}
}
