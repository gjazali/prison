package vz

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// macOS sockaddr_un.sun_path holds at most 103 characters plus a trailing NUL.
const darwinUnixSocketLimit = 103

func (driver *Driver) socketDirectory() (string, error) {
	base := driver.tempDir
	if base == "" {
		base = "/tmp"
	}
	dir := filepath.Join(base, fmt.Sprintf("pz-%d", driver.uid))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("cannot create socket directory %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("cannot inspect socket directory %s: %w", dir, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("socket path %s is not a real directory", dir)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && driver.uid >= 0 {
		if int(stat.Uid) != driver.uid {
			return "", fmt.Errorf("socket directory %s is not owned by uid %d",
				dir, driver.uid)
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("cannot secure socket directory %s: %w", dir, err)
	}
	return dir, nil
}

func (driver *Driver) boxSocketPath(name string) (string, error) {
	dir, err := driver.socketDirectory()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(driver.stateDirectory + "\x00" + name))
	path := filepath.Join(dir, "b-"+hex.EncodeToString(sum[:7])+".sock")
	if len(path) > darwinUnixSocketLimit {
		// Fall back to /tmp/pz-<uid> when TMPDIR itself is unusually long.
		fallback := filepath.Join("/tmp", fmt.Sprintf("pz-%d", driver.uid))
		if err := os.MkdirAll(fallback, 0o700); err != nil {
			return "", fmt.Errorf("unix socket path %s is too long", path)
		}
		path = filepath.Join(fallback, "b-"+hex.EncodeToString(sum[:7])+".sock")
	}
	return path, nil
}

func (driver *Driver) builderSocketPath() (string, error) {
	dir, err := driver.socketDirectory()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(driver.stateDirectory + "\x00builder"))
	path := filepath.Join(dir, "bld-"+hex.EncodeToString(sum[:6])+".sock")
	if len(path) > darwinUnixSocketLimit {
		fallback := filepath.Join("/tmp", fmt.Sprintf("pz-%d", driver.uid))
		if err := os.MkdirAll(fallback, 0o700); err != nil {
			return "", fmt.Errorf("unix socket path %s is too long", path)
		}
		path = filepath.Join(fallback, "bld-"+hex.EncodeToString(sum[:6])+".sock")
	}
	return path, nil
}
