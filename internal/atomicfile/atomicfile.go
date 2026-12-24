// Package atomicfile writes files by creating a temporary file in the same
// directory, syncing it to disk, and renaming it into place.
package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
)

func Write(path string, data []byte, mode os.FileMode) error {
	return WriteFunc(path, mode, func(file *os.File) error {
		_, err := file.Write(data)
		return err
	})
}

func WriteFunc(
	path string, mode os.FileMode, write func(*os.File) error,
) error {
	_, err := writeAtomic(path, mode, false, write)
	return err
}

// WriteInfo behaves like `Write` and returns the file info captured before
// closing and renaming the temporary file.
func WriteInfo(
	path string, data []byte, mode os.FileMode,
) (os.FileInfo, error) {
	return writeAtomic(path, mode, true, func(file *os.File) error {
		_, err := file.Write(data)
		return err
	})
}

func writeAtomic(
	path string, mode os.FileMode, wantInfo bool, write func(*os.File) error,
) (os.FileInfo, error) {
	temporary, err := os.CreateTemp(
		filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return nil, fmt.Errorf("cannot write %s: %w", path, err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return nil, fmt.Errorf("cannot set the mode of %s: %w", path, err)
	}
	err = write(temporary)
	if err == nil {
		err = temporary.Sync()
	}
	var info os.FileInfo
	if err == nil && wantInfo {
		info, err = temporary.Stat()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return nil, fmt.Errorf("cannot replace %s: %w", path, err)
	}
	return info, nil
}
