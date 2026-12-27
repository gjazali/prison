// Package rootfs unpacks an OCI image layout into a local directory and
// packs it into a sparse ext4 disk image.
package rootfs

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	whiteoutPrefix = ".wh."
	whiteoutOpaque = ".wh..wh..opq"
	xattrPAXPrefix = "SCHILY.xattr."
)

func openLayerTarStream(reader io.Reader) (io.Reader, func(), error) {
	buffered := bufio.NewReaderSize(reader, 256*1024)
	magic, peekErr := buffered.Peek(2)
	if peekErr == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(buffered)
		if err != nil {
			return nil, nil, err
		}
		return gz, func() { _ = gz.Close() }, nil
	}
	return buffered, func() {}, nil
}

func applyWhiteout(parent, base string) (bool, error) {
	if base == whiteoutOpaque {
		return true, clearDirectory(parent)
	}
	if name, ok := strings.CutPrefix(base, whiteoutPrefix); ok {
		if name == "" || name == "." || name == ".." ||
			strings.ContainsRune(name, '/') {
			return true, fmt.Errorf("invalid whiteout name %q", base)
		}
		return true, os.RemoveAll(filepath.Join(parent, name))
	}
	return false, nil
}

func cleanOCITarPath(name string) (string, bool) {
	if strings.ContainsRune(name, 0) {
		return "", false
	}
	trimmed := strings.TrimLeft(name, "/")
	if trimmed == "" {
		return ".", true
	}
	cleaned := path.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return cleaned, true
}

// resolveDirInRoot resolves a relative directory path inside `root` and
// creates missing directories. It follows symlinks relative to `root` so
// usr-merge paths such as `/bin` and `/var/run` match OCI extraction rules.
func resolveDirInRoot(root, relDir string) (string, error) {
	return resolveDirPath(root, relDir, true)
}

func resolveExistingDirInRoot(root, relDir string) (string, error) {
	return resolveDirPath(root, relDir, false)
}

func resolveDirPath(root, relDir string, create bool) (string, error) {
	if relDir == "" || relDir == "." {
		return root, nil
	}
	remaining := strings.Split(relDir, "/")
	var parts []string
	hops := 0
	for len(remaining) > 0 {
		part := remaining[0]
		remaining = remaining[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(parts) > 0 {
				parts = parts[:len(parts)-1]
			}
			continue
		}
		nextParts := append(append([]string(nil), parts...), part)
		candidate := filepath.Join(root, filepath.FromSlash(path.Join(nextParts...)))
		info, err := os.Lstat(candidate)
		if errors.Is(err, os.ErrNotExist) {
			if !create {
				return "", err
			}
			if mkErr := os.MkdirAll(candidate, 0o755); mkErr != nil {
				return "", mkErr
			}
			parts = nextParts
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			hops++
			if hops > 40 {
				return "", fmt.Errorf("too many symlink levels resolving %s", relDir)
			}
			linkTarget, readErr := os.Readlink(candidate)
			if readErr != nil {
				return "", readErr
			}
			if strings.HasPrefix(linkTarget, "/") {
				parts = nil
				linkTarget = strings.TrimPrefix(linkTarget, "/")
			}
			injected := strings.Split(linkTarget, "/")
			remaining = append(injected, remaining...)
			continue
		}
		if !info.IsDir() {
			if !create {
				return "", fmt.Errorf("%s is not a directory", candidate)
			}
			if rmErr := os.RemoveAll(candidate); rmErr != nil {
				return "", rmErr
			}
			if mkErr := os.MkdirAll(candidate, 0o755); mkErr != nil {
				return "", mkErr
			}
		}
		parts = nextParts
	}
	if len(parts) == 0 {
		return root, nil
	}
	return filepath.Join(root, filepath.FromSlash(path.Join(parts...))), nil
}

func resolveExistingSymlinkDir(root, dst string) (string, bool) {
	rel, err := filepath.Rel(root, dst)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	resolved, err := resolveExistingDirInRoot(root, filepath.ToSlash(rel))
	if err != nil {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return resolved, true
}

func clearDirectory(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func extractTarXattrs(hdr *tar.Header) map[string][]byte {
	if len(hdr.PAXRecords) == 0 {
		return nil
	}
	var out map[string][]byte
	for k, v := range hdr.PAXRecords {
		if attr, ok := strings.CutPrefix(k, xattrPAXPrefix); ok && attr != "" {
			if out == nil {
				out = map[string][]byte{}
			}
			out[attr] = []byte(v)
		}
	}
	return out
}
