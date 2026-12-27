package ocilayout

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"prison/internal/atomicfile"
	"prison/internal/flock"
)

const locksDirectory = ".locks"

// Store manages OCI image directories stored under a root directory.
type Store struct {
	Root string
}

// ImageDir returns the directory storing tag's OCI layout and metadata.
func (store Store) ImageDir(tag string) string {
	return filepath.Join(store.Root, EscapeTag(tag))
}

// LayoutPath returns the OCI layout directory for tag.
func (store Store) LayoutPath(tag string) string {
	return filepath.Join(store.ImageDir(tag), LayoutDirectory)
}

// DiskPath returns the path to diskFile inside tag's image directory.
func (store Store) DiskPath(tag, diskFile string) string {
	return filepath.Join(store.ImageDir(tag), diskFile)
}

// Exists reports whether tag has a stored OCI layout.
func (store Store) Exists(tag string) (bool, error) {
	if err := ValidateTag(tag); err != nil {
		return false, err
	}
	_, err := os.Stat(filepath.Join(store.LayoutPath(tag), "index.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// List returns the sorted OCI tags stored under the root directory.
func (store Store) List() ([]string, error) {
	entries, err := os.ReadDir(store.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot list images: %w", err)
	}
	seen := make(map[string]bool, len(entries))
	images := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		directory := filepath.Join(store.Root, entry.Name())
		if _, err := os.Stat(filepath.Join(directory, LayoutDirectory, "index.json")); err != nil {
			continue
		}
		tag := StoredImageTag(directory, entry.Name())
		if tag == "" || seen[tag] {
			continue
		}
		seen[tag] = true
		images = append(images, tag)
	}
	sort.Strings(images)
	return images, nil
}

// LockImage acquires an exclusive per-tag lock so concurrent builds,
// compositions, disk packs, and deletions do not collide.
func (store Store) LockImage(tag string) (func(), error) {
	if err := ValidateTag(tag); err != nil {
		return nil, err
	}
	lockDir := filepath.Join(store.Root, locksDirectory)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", lockDir, err)
	}
	return flock.Lock(filepath.Join(lockDir, EscapeTag(tag)+".lock"))
}

// Delete removes the image directory for tag.
func (store Store) Delete(tag string) error {
	if err := ValidateTag(tag); err != nil {
		return err
	}
	unlock, err := store.LockImage(tag)
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.RemoveAll(store.ImageDir(tag)); err != nil {
		return fmt.Errorf("cannot delete image %s: %w", tag, err)
	}
	return nil
}

// CommitLayout acquires the image lock, replaces the stored OCI layout for
// `tag` with `partialLayout`, writes `TagFileName`, and removes any stale
// packed disk image.
func (store Store) CommitLayout(tag, partialLayout, diskFile string) error {
	unlock, err := store.LockImage(tag)
	if err != nil {
		return err
	}
	defer unlock()
	return store.commitLayout(tag, partialLayout, diskFile)
}

// CommitLayoutLocked replaces the stored OCI layout for `tag` when the caller
// already holds `LockImage(tag)`.
func (store Store) CommitLayoutLocked(tag, partialLayout, diskFile string) error {
	return store.commitLayout(tag, partialLayout, diskFile)
}

func (store Store) commitLayout(tag, partialLayout, diskFile string) error {
	if err := ValidateTag(tag); err != nil {
		return err
	}
	if _, err := os.Stat(partialLayout); err != nil {
		return fmt.Errorf("cannot store OCI layout for %s: %w", tag, err)
	}
	tagPath := filepath.Join(store.ImageDir(tag), TagFileName)
	if err := atomicfile.Write(tagPath, []byte(tag+"\n"), 0o644); err != nil {
		_ = os.RemoveAll(partialLayout)
		return fmt.Errorf("cannot write image tag for %s: %w", tag, err)
	}
	layout := store.LayoutPath(tag)
	backup := ""
	if _, err := os.Stat(layout); err == nil {
		backup = layout + ".previous"
		if err := os.RemoveAll(backup); err != nil {
			_ = os.RemoveAll(partialLayout)
			return fmt.Errorf("cannot clear backup %s: %w", backup, err)
		}
		if err := os.Rename(layout, backup); err != nil {
			_ = os.RemoveAll(partialLayout)
			return fmt.Errorf("cannot replace %s: %w", layout, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		_ = os.RemoveAll(partialLayout)
		return fmt.Errorf("cannot inspect %s: %w", layout, err)
	}
	if err := os.Rename(partialLayout, layout); err != nil {
		_ = os.RemoveAll(partialLayout)
		if backup != "" {
			if rollbackErr := os.Rename(backup, layout); rollbackErr != nil {
				return fmt.Errorf("cannot store OCI layout for %s: %w",
					tag, errors.Join(err, rollbackErr))
			}
		}
		return fmt.Errorf("cannot store OCI layout for %s: %w", tag, err)
	}
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	if diskFile != "" {
		return os.RemoveAll(store.DiskPath(tag, diskFile))
	}
	return nil
}

func (store Store) lockImages(tags []string) (func(), error) {
	seen := make(map[string]struct{}, len(tags))
	keys := make([]string, 0, len(tags))
	for _, tag := range tags {
		if err := ValidateTag(tag); err != nil {
			return nil, err
		}
		key := EscapeTag(tag)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	lockDir := filepath.Join(store.Root, locksDirectory)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", lockDir, err)
	}
	unlocks := make([]func(), 0, len(keys))
	releaseAll := func() {
		for index := len(unlocks) - 1; index >= 0; index-- {
			unlocks[index]()
		}
	}
	for _, key := range keys {
		unlock, err := flock.Lock(filepath.Join(lockDir, key+".lock"))
		if err != nil {
			releaseAll()
			return nil, err
		}
		unlocks = append(unlocks, unlock)
	}
	return releaseAll, nil
}

// Compose builds tag by stacking baseTag with inmateTags delta layers and
// commits the resulting OCI layout into the store.
func (store Store) Compose(tag, baseTag string, inmateTags []string, diskFile string) error {
	tagsToLock := make([]string, 0, 2+len(inmateTags))
	tagsToLock = append(tagsToLock, tag, baseTag)
	tagsToLock = append(tagsToLock, inmateTags...)
	unlock, err := store.lockImages(tagsToLock)
	if err != nil {
		return err
	}
	defer unlock()

	imageDir := store.ImageDir(tag)
	if err := os.MkdirAll(imageDir, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", imageDir, err)
	}
	workDir, err := os.MkdirTemp(imageDir, "compose-*")
	if err != nil {
		return fmt.Errorf("cannot create staging directory for %s: %w", tag, err)
	}
	defer os.RemoveAll(workDir)
	partial := filepath.Join(workDir, LayoutDirectory)

	inmateLayouts := make([]string, len(inmateTags))
	for i, inmateTag := range inmateTags {
		inmateLayouts[i] = store.LayoutPath(inmateTag)
	}
	if err := Compose(partial, tag, store.LayoutPath(baseTag), inmateLayouts); err != nil {
		return fmt.Errorf("cannot compose image %s: %w", tag, err)
	}
	return store.commitLayout(tag, partial, diskFile)
}

// NamedImageContexts builds BuildKit `--oci-layout` and `--opt context:`
// arguments for each stored image referenced in values. When layoutRef is nil,
// the host layout path is used.
func (store Store) NamedImageContexts(
	values []string, layoutRef func(tag string) string,
) ([]string, error) {
	var arguments []string
	seen := map[string]bool{}
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		if ValidateTag(value) != nil {
			continue
		}
		seen[value] = true
		present, err := store.Exists(value)
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		digest, err := LayoutDigest(store.LayoutPath(value))
		if err != nil {
			return nil, err
		}
		alias := fmt.Sprintf("image%d", len(seen))
		target := store.LayoutPath(value)
		if layoutRef != nil {
			target = layoutRef(value)
		}
		arguments = append(arguments,
			"--oci-layout", alias+"="+target,
			"--opt", "context:"+value+"=oci-layout://"+alias+"@"+digest)
	}
	return arguments, nil
}
