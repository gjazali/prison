package checkpoint

import (
	"os"
	"path/filepath"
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
