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
	return driver.ensureSecureSocketDir(base)
}

func (driver *Driver) ensureSecureSocketDir(base string) (string, error) {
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

func (driver *Driver) socketPathFor(fileName string) (string, error) {
	dir, err := driver.socketDirectory()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, fileName)
	if len(path) <= darwinUnixSocketLimit {
		return path, nil
	}
	// Fall back to /tmp/pz-<uid> when TMPDIR itself is too long for sun_path.
	fallback, err := driver.ensureSecureSocketDir("/tmp")
	if err != nil {
		return "", fmt.Errorf("unix socket path %s is too long: %w", path, err)
	}
	path = filepath.Join(fallback, fileName)
	if len(path) > darwinUnixSocketLimit {
		return "", fmt.Errorf("unix socket path %s is too long", path)
	}
	return path, nil
}

func (driver *Driver) boxSocketPath(name string) (string, error) {
	sum := sha256.Sum256([]byte(driver.vm.StateDirectory() + "\x00" + name))
	return driver.socketPathFor("b-" + hex.EncodeToString(sum[:7]) + ".sock")
}

func (driver *Driver) builderSocketPath() (string, error) {
	sum := sha256.Sum256([]byte(driver.vm.StateDirectory() + "\x00builder"))
	return driver.socketPathFor("bld-" + hex.EncodeToString(sum[:6]) + ".sock")
}
