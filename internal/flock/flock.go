// Package flock provides advisory file locks backed by flock(2).
package flock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

func flockRetry(fd, how int) error {
	for {
		err := unix.Flock(fd, how)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func openAndLock(path string, how int) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", path, err)
	}
	if err := flockRetry(int(file.Fd()), how); err != nil {
		file.Close()
		return nil, fmt.Errorf("cannot lock %s: %w", path, err)
	}
	return func() { _ = file.Close() }, nil
}

// Lock opens or creates path and acquires an exclusive advisory lock.
// Call the returned function to release the lock.
func Lock(path string) (func(), error) {
	return openAndLock(path, unix.LOCK_EX)
}

// LockShared opens or creates path and acquires a shared advisory lock.
// Call the returned function to release the lock.
func LockShared(path string) (func(), error) {
	return openAndLock(path, unix.LOCK_SH)
}

// LockExclusiveContext polls for an exclusive lock on path until acquired or
// ctx finishes.
func LockExclusiveContext(
	ctx context.Context, path string, pollInterval time.Duration,
) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", path, err)
	}
	for {
		err := flockRetry(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { _ = file.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			file.Close()
			return nil, fmt.Errorf("cannot lock %s: %w", path, err)
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// LockDir makes sure that dir exists with dirMode and acquires an exclusive
// lock on `<dir>/.lock`.
func LockDir(dir string, dirMode os.FileMode) (func(), error) {
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", dir, err)
	}
	return Lock(filepath.Join(dir, ".lock"))
}
