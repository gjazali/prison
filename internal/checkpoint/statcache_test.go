package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatCacheHitAndInvalidation(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "cached.txt", "initial content\n", 0o644)
	past := time.Now().Add(-10 * time.Second)
	target := filepath.Join(store.Project, "cached.txt")
	if err := os.Chtimes(target, past, past); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	first := mustTake(t, store, "seed")
	firstManifest := mustManifest(t, store, first.ID).Index()

	scanned, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scanned.Index()["cached.txt"].Digest !=
		firstManifest["cached.txt"].Digest {
		t.Fatalf("cached digest changed unexpectedly")
	}
	if _, err := os.Stat(filepath.Join(store.Dir, statCacheFile)); err != nil {
		t.Fatalf("statcache missing: %v", err)
	}

	// Same-length edit updates mtime and ctime and invalidates the cache.
	writeProjectFile(t, store, "cached.txt", "updated content\n", 0o644)
	updated, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan after edit: %v", err)
	}
	if updated.Index()["cached.txt"].Digest ==
		firstManifest["cached.txt"].Digest {
		t.Errorf("Scan returned stale digest after same-length file edit")
	}
}

func TestStatCacheRejectsInvalidDigestAndPath(t *testing.T) {
	validDigest := strings.Repeat("a", 64)
	badLines := []string{
		"420\t10\t1\t1\t1\t1\t../../etc/passwd\ta.txt",
		"420\t10\t1\t1\t1\t1\tshort\ta.txt",
		"420\t10\t1\t1\t1\t1\t" + strings.Repeat("A", 64) + "\ta.txt",
		"420\t-1\t1\t1\t1\t1\t" + validDigest + "\ta.txt",
		"420\t10\t1\t1\t1\t1\t" + validDigest + "\t.",
		"420\t10\t1\t1\t1\t1\t" + validDigest + "\t./a.txt",
		"420\t10\t1\t1\t1\t1\t" + validDigest + "\t../a.txt",
	}
	for _, line := range badLines {
		if entry, ok := parseStatCacheLine(line); ok {
			t.Errorf("parseStatCacheLine(%q) = %+v, want false", line, entry)
		}
	}
	if _, ok := parseStatCacheLine(
		"420\t10\t1\t1\t1\t1\t" + validDigest + "\tsub/a.txt",
	); !ok {
		t.Error("parseStatCacheLine(valid) = false, want true")
	}
}
