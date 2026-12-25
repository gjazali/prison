package checkpoint

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPruneCountsWhatItReclaims(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "shared.txt", "shared\n", 0o644)
	writeProjectFile(t, store, "doomed.txt", "0123456789\n", 0o644)
	mustTake(t, store, "first")
	if err := os.Remove(
		filepath.Join(store.Project, "doomed.txt")); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	mustTake(t, store, "second")

	if removed, freed, err := store.Prune(); err != nil ||
		removed != 0 || freed != 0 {
		t.Errorf("Prune = %d, %d, %v, want 0, 0, nil",
			removed, freed, err)
	}
	if err := store.Remove("1"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if count, bytes, err := store.CheckPrune(); err != nil ||
		count != 1 || bytes != 11 {
		t.Errorf("CheckPrune = %d, %d, %v, want 1, 11, nil",
			count, bytes, err)
	}
	removed, freed, err := store.Prune()
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if removed != 1 || freed != 11 {
		t.Errorf("Prune = %d objects, %d bytes, want 1 and 11", removed, freed)
	}
	manifest := mustManifest(t, store, "0002").Index()
	if _, err := store.Blob(manifest["shared.txt"].Digest); err != nil {
		t.Errorf("Blob(shared.txt) = %v, want nil", err)
	}
	if removed, freed, err := store.Prune(); err != nil ||
		removed != 0 || freed != 0 {
		t.Errorf("second Prune = %d, %d, %v, want 0, 0, nil",
			removed, freed, err)
	}
}
