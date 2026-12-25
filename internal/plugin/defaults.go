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

type defaultFileVisitor struct {
	onDir     func(relative, slash string) error
	onFile    func(source, relative, slash string, mode fs.FileMode) error
	onSymlink func(slash string)
}

// ApplyDefaults copies files from `~/.prison/defaults/<inmate>/` into a
// project's persisted inmate home and deep-merges existing JSON objects.
func ApplyDefaults(
	defaultsDir, persistedHome string,
) (carried []string, notes []string, err error) {
	exists, err := checkDefaultsDir(defaultsDir)
	if err != nil || !exists {
		return nil, nil, err
	}
	destination, err := openPersistedRoot(persistedHome)
	if err != nil {
		return nil, nil, err
	}
	defer destination.Close()

	walkErr := walkDefaultFiles(defaultsDir, defaultFileVisitor{
		onSymlink: func(slash string) {
			notes = append(notes, fmt.Sprintf(
				"skipped symlink %s in defaults", slash))
		},
		onDir: func(relative, slash string) error {
			if err := destination.MkdirAll(relative, 0o700); err != nil {
				return fmt.Errorf("cannot create %s: %w", slash, err)
			}
			return nil
		},
		onFile: func(
			source, relative, slash string, mode fs.FileMode,
		) error {
			if err := applyDefaultFile(
				source, destination, relative, mode); err != nil {
				return err
			}
			carried = append(carried, slash)
			return nil
		},
	})
	if walkErr != nil {
		return carried, notes, walkErr
	}
	sort.Strings(carried)
	return carried, notes, nil
}

// ListDefaultFiles returns slash-separated paths of regular files inside
// `defaultsDir`, or nil when `defaultsDir` does not exist.
func ListDefaultFiles(defaultsDir string) ([]string, error) {
	exists, err := checkDefaultsDir(defaultsDir)
	if err != nil || !exists {
		return nil, err
	}
	var files []string
	walkErr := walkDefaultFiles(defaultsDir, defaultFileVisitor{
		onFile: func(_, _, slash string, _ fs.FileMode) error {
			files = append(files, slash)
			return nil
		},
	})
	if walkErr != nil {
		return nil, walkErr
	}
	sort.Strings(files)
	return files, nil
}

func checkDefaultsDir(defaultsDir string) (bool, error) {
	if defaultsDir == "" {
		return false, nil
	}
	info, err := os.Lstat(defaultsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot read %s: %w", defaultsDir, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return false, fmt.Errorf(
			"defaults directory %s must not be a symlink", defaultsDir)
	}
	if !info.IsDir() {
		return false, fmt.Errorf(
			"defaults path %s is not a directory", defaultsDir)
	}
	return true, nil
}

func walkDefaultFiles(defaultsDir string, visit defaultFileVisitor) error {
	return filepath.WalkDir(defaultsDir,
		func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path == defaultsDir || entry.Name() == ".DS_Store" {
				return nil
			}
			relative, err := filepath.Rel(defaultsDir, path)
			if err != nil {
				return err
			}
			slash := filepath.ToSlash(relative)
			if entry.Type()&fs.ModeSymlink != 0 {
				if visit.onSymlink != nil {
					visit.onSymlink(slash)
				}
				return nil
			}
			if entry.IsDir() {
				if visit.onDir != nil {
					return visit.onDir(relative, slash)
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
			if visit.onFile != nil {
				return visit.onFile(
					path, relative, slash, fileInfo.Mode().Perm())
			}
			return nil
		})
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
			existing, found, err := readJSONObject(destination, target)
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
			if existingMap, ok := target[key].(map[string]any); ok {
				deepMergeObjects(existingMap, overlayMap)
				continue
			}
		}
		target[key] = overlayValue
	}
}
