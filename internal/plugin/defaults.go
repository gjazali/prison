package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ApplyDefaults copies files from a Prison-managed global defaults directory
// (`~/.prison/defaults/<inmate>/`) into a project's persisted inmate home.
//
// Files are copied (never mounted or symlinked) so a compromised box in one
// project can never mutate global defaults or affect another project.
// Existing JSON objects in `persistedHome` are recursively deep-merged with
// JSON objects from `defaultsDir` so unrelated box-owned keys survive.
func ApplyDefaults(
	defaultsDir, persistedHome string,
) (carried []string, notes []string, err error) {
	if defaultsDir == "" {
		return nil, nil, nil
	}
	info, err := os.Lstat(defaultsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read %s: %w", defaultsDir, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("defaults directory %s must not be a symlink", defaultsDir)
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("defaults path %s is not a directory", defaultsDir)
	}
	if err := os.MkdirAll(persistedHome, 0o700); err != nil {
		return nil, nil, fmt.Errorf("cannot create %s: %w", persistedHome, err)
	}
	destination, err := os.OpenRoot(persistedHome)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot open %s: %w", persistedHome, err)
	}
	defer destination.Close()

	walkErr := filepath.WalkDir(defaultsDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == defaultsDir {
			return nil
		}
		if entry.Name() == ".DS_Store" {
			return nil
		}
		relative, err := filepath.Rel(defaultsDir, path)
		if err != nil {
			return err
		}
		slash := filepath.ToSlash(relative)
		if entry.Type()&fs.ModeSymlink != 0 {
			notes = append(notes, fmt.Sprintf("skipped symlink %s in defaults", slash))
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			if err := destination.MkdirAll(relative, 0o700); err != nil {
				return fmt.Errorf("cannot create %s: %w", slash, err)
			}
			return nil
		}
		fileInfo, err := entry.Info()
		if err != nil {
			return err
		}
		if !fileInfo.Mode().IsRegular() {
			return nil
		}
		if err := applyDefaultFile(path, destination, relative, fileInfo.Mode().Perm()); err != nil {
			return err
		}
		carried = append(carried, slash)
		return nil
	})
	if walkErr != nil {
		return carried, notes, walkErr
	}
	sort.Strings(carried)
	return carried, notes, nil
}

// ListDefaultFiles returns the relative slash-separated paths of regular files
// inside `defaultsDir`, or nil if `defaultsDir` does not exist.
func ListDefaultFiles(defaultsDir string) ([]string, error) {
	if defaultsDir == "" {
		return nil, nil
	}
	info, err := os.Lstat(defaultsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", defaultsDir, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("defaults directory %s must not be a symlink", defaultsDir)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("defaults path %s is not a directory", defaultsDir)
	}
	var files []string
	walkErr := filepath.WalkDir(defaultsDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == defaultsDir || entry.Name() == ".DS_Store" {
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		fileInfo, err := entry.Info()
		if err != nil {
			return err
		}
		if !fileInfo.Mode().IsRegular() {
			return nil
		}
		relative, err := filepath.Rel(defaultsDir, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(relative))
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	sort.Strings(files)
	return files, nil
}

func applyDefaultFile(
	source string, destination *os.Root, target string, mode fs.FileMode,
) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", source, err)
	}
	if strings.HasSuffix(strings.ToLower(target), ".json") {
		var overlay map[string]any
		if json.Unmarshal(data, &overlay) == nil && overlay != nil {
			existing, found, err := readJSONObject(destination.ReadFile, target)
			if err != nil {
				return fmt.Errorf("cannot update %s: %w", target, err)
			}
			if found {
				deepMergeObjects(existing, overlay)
				return writeJSONObject(destination, target, existing)
			}
		}
	}
	return writeInside(destination, target, data, mode)
}

func deepMergeObjects(target, overlay map[string]any) {
	for key, overlayValue := range overlay {
		overlayMap, overlayIsMap := overlayValue.(map[string]any)
		if overlayIsMap {
			if existingMap, existingIsMap := target[key].(map[string]any); existingIsMap {
				deepMergeObjects(existingMap, overlayMap)
				continue
			}
		}
		target[key] = overlayValue
	}
}
