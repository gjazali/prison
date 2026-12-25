package plugin

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

var errNotJSONObject = errors.New("is not a JSON object")

func openPersistedRoot(persistedHome string) (*os.Root, error) {
	if err := os.MkdirAll(persistedHome, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", persistedHome, err)
	}
	destination, err := os.OpenRoot(persistedHome)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", persistedHome, err)
	}
	return destination, nil
}

// readRegularFile reads a regular file inside `root`. It returns `nil`,
// `false`, and a nil error only when the file does not exist.
func readRegularFile(
	root *os.Root, name, label string,
) ([]byte, bool, error) {
	info, err := root.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cannot read %s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf(
			"cannot read %s: not a regular file", label)
	}
	data, err := root.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cannot read %s: %w", label, err)
	}
	return data, true, nil
}

// readJSONObject parses a regular JSON object file inside `root`. It returns
// an empty map, `false`, and a nil error only when the file does not exist.
func readJSONObject(
	root *os.Root, name string,
) (map[string]any, bool, error) {
	return readJSONObjectLabeled(root, name, name)
}

func readJSONObjectLabeled(
	root *os.Root, name, label string,
) (map[string]any, bool, error) {
	data, found, err := readRegularFile(root, name, label)
	if err != nil {
		return nil, false, err
	}
	if !found {
		return map[string]any{}, false, nil
	}
	document := map[string]any{}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, false, fmt.Errorf(
			"%s %w: %w", label, errNotJSONObject, err)
	}
	if document == nil {
		return nil, false, fmt.Errorf("%s %w", label, errNotJSONObject)
	}
	return document, true, nil
}

func writeJSONObject(
	destination *os.Root, name string, document map[string]any,
) error {
	data, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", name, err)
	}
	return writeInside(destination, name, append(data, '\n'), 0o600)
}

func writeInside(
	destination *os.Root, name string, data []byte, mode fs.FileMode,
) error {
	dir := filepath.Dir(name)
	if err := destination.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", dir, err)
	}
	if err := refuseEscapingDestinationSymlink(destination, name); err != nil {
		return fmt.Errorf("cannot write %s: %w", name, err)
	}
	return writeRootAtomic(destination, name, data, mode)
}

// refuseEscapingDestinationSymlink rejects a symlink that points outside the
// root before `Rename` can silently replace it.
func refuseEscapingDestinationSymlink(destination *os.Root, name string) error {
	info, err := destination.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return checkSymlinkInside(destination, name, info)
}

func checkSymlinkInside(
	destination *os.Root, name string, info fs.FileInfo,
) error {
	if info.Mode()&fs.ModeSymlink == 0 {
		return nil
	}
	if _, statErr := destination.Stat(name); statErr != nil &&
		!errors.Is(statErr, fs.ErrNotExist) {
		return statErr
	}
	return nil
}

func writeRootAtomic(
	destination *os.Root, name string, data []byte, mode fs.FileMode,
) error {
	dir := filepath.Dir(name)
	base := filepath.Base(name)
	file, tempName, err := createRootTemp(destination, dir, base, mode)
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", name, err)
	}
	defer func() {
		if tempName != "" {
			_ = destination.Remove(tempName)
		}
	}()
	_, err = file.Write(data)
	if err == nil {
		err = file.Chmod(mode)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", name, err)
	}
	if err := destination.Rename(tempName, name); err != nil {
		return fmt.Errorf("cannot write %s: %w", name, err)
	}
	tempName = ""
	return nil
}

func createRootTemp(
	destination *os.Root, dir, base string, mode fs.FileMode,
) (*os.File, string, error) {
	var random [8]byte
	for range 32 {
		if _, err := rand.Read(random[:]); err != nil {
			return nil, "", err
		}
		tempName := fmt.Sprintf(
			".%s.%s.tmp", base, hex.EncodeToString(random[:]))
		if dir != "." {
			tempName = filepath.Join(dir, tempName)
		}
		file, err := destination.OpenFile(
			tempName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		return file, tempName, nil
	}
	return nil, "", fmt.Errorf("cannot allocate temporary file for %s", base)
}

func containerFor(
	document map[string]any, segments []string, dotted, name string,
) (map[string]any, []string) {
	var notes []string
	container := document
	for _, segment := range segments {
		next, isObject := container[segment].(map[string]any)
		if !isObject {
			if _, present := container[segment]; present {
				notes = append(notes, fmt.Sprintf(
					"%s: replaced %s because it was not an object",
					name, dotted))
			}
			next = map[string]any{}
			container[segment] = next
		}
		container = next
	}
	return container, notes
}

func ensureObjectAtPath(document map[string]any, dotted string) map[string]any {
	container, _ := containerFor(
		document, strings.Split(dotted, "."), dotted, "")
	return container
}

func removeDotted(document map[string]any, dotted string) {
	segments := strings.Split(dotted, ".")
	container := document
	for _, segment := range segments[:len(segments)-1] {
		next, isObject := container[segment].(map[string]any)
		if !isObject {
			return
		}
		container = next
	}
	delete(container, segments[len(segments)-1])
}

func lookupDotted(document map[string]any, dotted string) (string, bool) {
	segments := strings.Split(dotted, ".")
	var current any = document
	for _, segment := range segments {
		object, isObject := current.(map[string]any)
		if !isObject {
			return "", false
		}
		value, present := object[segment]
		if !present {
			return "", false
		}
		current = value
	}
	text, isText := current.(string)
	return text, isText
}
