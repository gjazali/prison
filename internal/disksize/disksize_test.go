package disksize

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestAllocatedBytesEmptyAndMissing(t *testing.T) {
	if got := AllocatedBytes(filepath.Join(t.TempDir(), "missing")); got != 0 {
		t.Fatalf("AllocatedBytes(missing) = %d, want 0", got)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "nested", "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := AllocatedBytes(dir); got != 0 {
		t.Fatalf("AllocatedBytes(empty dir) = %d, want 0", got)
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
	if before == 0 {
		t.Fatal("AllocatedBytes(64KiB file) = 0, want > 0")
	}
	if err := os.Link(blobA, blobB); err != nil {
		t.Fatal(err)
	}
	after := AllocatedBytes(dir)
	if after != before {
		t.Fatalf("AllocatedBytes doubled hardlinked blob: before=%d after=%d",
			before, after)
	}
}

func TestAllocatedBytesCountsSparseFileBlocks(t *testing.T) {
	dir := t.TempDir()
	sparsePath := filepath.Join(dir, "workspace.ext4")
	file, err := os.OpenFile(sparsePath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	const logicalSize = int64(64) << 30
	if err := file.Truncate(logicalSize); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	allocated := AllocatedBytes(dir)
	if allocated >= 1<<20 {
		t.Fatalf("AllocatedBytes(64GiB sparse) = %d, want < 1MiB", allocated)
	}
}

func TestFormatBytes(t *testing.T) {
	cases := []struct {
		bytes int64
		want  string
	}{
		{0, "0B"},
		{512, "512B"},
		{1023, "1023B"},
		{1024, "1.0K"},
		{1536, "1.5K"},
		{1024 * 1024, "1.0M"},
		{64 << 30, "64.0G"},
		{2 << 40, "2.0T"},
		{1 << 50, "1.0P"},
	}
	for _, tc := range cases {
		if got := FormatBytes(tc.bytes); got != tc.want {
			t.Errorf("FormatBytes(%d) = %q, want %q", tc.bytes, got, tc.want)
		}
	}
}
