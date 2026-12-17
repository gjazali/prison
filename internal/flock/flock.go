// Package flock provides advisory exclusive file locks backed by flock(2).
package flock

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Lock opens or creates path and acquires an exclusive advisory lock.
// Call the returned function to release the lock.
func Lock(path string) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", path, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		file.Close()
		return nil, fmt.Errorf("cannot lock %s: %w", path, err)
	}
	return func() { file.Close() }, nil
}

// LockDir ensures dir exists with dirMode and acquires an exclusive lock on
// `<dir>/.lock`.
func LockDir(dir string, dirMode os.FileMode) (func(), error) {
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", dir, err)
	}
	return Lock(filepath.Join(dir, ".lock"))
}
