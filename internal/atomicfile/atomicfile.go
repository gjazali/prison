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

// WriteWithoutBarrier writes atomically and flushes file data without a
// per-file disk barrier on platforms that support batch barriers. A subsequent
// `CommitBatch` flushes the batch to durable storage.
func WriteWithoutBarrier(path string, data []byte, mode os.FileMode) error {
	_, err := writeAtomic(path, mode, false, syncWithoutBarrier,
		func(file *os.File) error {
			_, err := file.Write(data)
			return err
		})
	return err
}

func WriteFunc(
	path string, mode os.FileMode, write func(*os.File) error,
) error {
	_, err := writeAtomic(path, mode, false, (*os.File).Sync, write)
	return err
}

// WriteInfo behaves like `Write` and returns the file info captured before
// closing and renaming the temporary file.
func WriteInfo(
	path string, data []byte, mode os.FileMode,
) (os.FileInfo, error) {
	return writeAtomic(path, mode, true, (*os.File).Sync,
		func(file *os.File) error {
			_, err := file.Write(data)
			return err
		})
}

// WriteStaged writes to a temporary file in `directory` matching `pattern`,
// syncs it, and renames it to the path returned by `write`. An empty path
// discards the temporary file without error.
func WriteStaged(
	directory, pattern string, mode os.FileMode,
	write func(*os.File) (string, error),
) error {
	return writeStaged(directory, pattern, mode, (*os.File).Sync, write)
}

// WriteStagedWithoutBarrier writes a staged file and flushes its data without
// a per-file disk barrier on platforms that support batch barriers. A
// subsequent `CommitBatch` flushes the batch to durable storage.
func WriteStagedWithoutBarrier(
	directory, pattern string, mode os.FileMode,
	write func(*os.File) (string, error),
) error {
	return writeStaged(directory, pattern, mode, syncWithoutBarrier, write)
}

// SyncDir flushes directory entry changes for `directory` to storage.
func SyncDir(directory string) error {
	return syncDirectory(directory)
}

// CommitBatch flushes a batch of files written with `WriteWithoutBarrier` or
// `WriteStagedWithoutBarrier` and their directory entries to durable storage.
func CommitBatch(rootDirectory string, directories []string) error {
	return commitBatch(rootDirectory, directories)
}

func writeStaged(
	directory, pattern string, mode os.FileMode,
	syncFile func(*os.File) error,
	write func(*os.File) (string, error),
) error {
	temporary, err := os.CreateTemp(directory, pattern)
	if err != nil {
		return fmt.Errorf("cannot create a temporary file in %s: %w",
			directory, err)
	}
	temporaryPath := temporary.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return fmt.Errorf("cannot set the mode of %s: %w",
			temporaryPath, err)
	}
	destination, err := write(temporary)
	if err == nil && destination != "" {
		err = syncFile(temporary)
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if destination == "" {
		return nil
	}
	if err := os.Rename(temporaryPath, destination); err != nil {
		return fmt.Errorf("cannot replace %s: %w", destination, err)
	}
	committed = true
	return nil
}

func writeAtomic(
	path string, mode os.FileMode, wantInfo bool,
	syncFile func(*os.File) error,
	write func(*os.File) error,
) (os.FileInfo, error) {
	temporary, err := os.CreateTemp(
		filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return nil, fmt.Errorf("cannot write %s: %w", path, err)
	}
	temporaryPath := temporary.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return nil, fmt.Errorf("cannot set the mode of %s: %w", path, err)
	}
	err = write(temporary)
	if err == nil {
		err = syncFile(temporary)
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
	committed = true
	return info, nil
}
