package checkpoint

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func (store *Store) pruneExcessAutomatic(
	maxAutomatic int, keepID string, protectIDs ...string,
) {
	if maxAutomatic <= 0 {
		return
	}
	identifiers, err := store.identifiers()
	if err != nil {
		return
	}
	var autoIDs []string
	for _, id := range identifiers {
		meta, err := store.Metadata(id)
		if err == nil && meta.Automatic {
			autoIDs = append(autoIDs, id)
		}
	}
	if len(autoIDs) <= maxAutomatic {
		return
	}
	protected := make(map[string]bool, 1+len(protectIDs))
	addProtected := func(id string) {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			return
		}
		protected[trimmed] = true
		if number, err := strconv.Atoi(trimmed); err == nil {
			protected[formatCheckpointID(number)] = true
		}
	}
	addProtected(keepID)
	for _, id := range protectIDs {
		addProtected(id)
	}
	excess := len(autoIDs) - maxAutomatic
	removedAny := false
	for _, id := range autoIDs {
		if excess <= 0 {
			break
		}
		if protected[id] {
			continue
		}
		if err := store.Remove(id); err == nil {
			removedAny = true
			excess--
		}
	}
	if removedAny {
		_, _, _ = store.Prune()
	}
}

// Prune returns the count of removed objects and the bytes freed. It also
// removes leftover `partial-*` files because no manifest references them.
func (store *Store) Prune() (int, int64, error) {
	return store.prune(false)
}

// CheckPrune reports how many unreferenced objects and bytes `Prune` would
// remove without modifying the store.
func (store *Store) CheckPrune() (int, int64, error) {
	return store.prune(true)
}

func (store *Store) prune(dryRun bool) (int, int64, error) {
	identifiers, err := store.identifiers()
	if err != nil {
		return 0, 0, err
	}
	referenced := map[string]bool{}
	activeIDs := make(map[string]bool, len(identifiers))
	for _, identifier := range identifiers {
		activeIDs[identifier] = true
		manifest, err := store.Manifest(identifier)
		if err != nil {
			return 0, 0, err
		}
		for _, entry := range manifest {
			if entry.Digest != "" {
				referenced[entry.Digest] = true
			}
		}
	}
	pruneBackedUpGitObjects(store.GitBackupDir(), activeIDs, dryRun)

	root := filepath.Join(store.Dir, objectsDirectory)
	shards, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("cannot read the object store: %w", err)
	}
	removed := 0
	var freed int64
	for _, shard := range shards {
		if !shard.IsDir() {
			if !dryRun {
				os.Remove(filepath.Join(root, shard.Name()))
			}
			continue
		}
		objects, err := os.ReadDir(filepath.Join(root, shard.Name()))
		if err != nil {
			return 0, 0, fmt.Errorf("cannot read the object store: %w", err)
		}
		for _, object := range objects {
			if referenced[shard.Name()+object.Name()] {
				continue
			}
			path := filepath.Join(root, shard.Name(), object.Name())
			information, err := object.Info()
			if err != nil {
				continue
			}
			if !dryRun {
				if err := os.Remove(path); err != nil {
					continue
				}
			}
			removed++
			freed += information.Size()
		}
	}
	return removed, freed, nil
}
