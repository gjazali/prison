// Package fstree copies `fs.FS` trees to disk and skips transient
// development directories and files.
package fstree

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	directoryMode = 0o755
	// fileMode applies to every file because embedded filesystems carry no
	// modes. Dockerfiles set other modes with `COPY --chmod`.
	fileMode = 0o644
)

var ignoredNames = map[string]bool{
	".git":         true,
	".DS_Store":    true,
	"__pycache__":  true,
	"node_modules": true,
}

// IsIgnored reports whether `name` is excluded from build contexts and plugin
// tree hashes so approvals cover the same files that builds see.
func IsIgnored(name string) bool {
	return ignoredNames[name]
}

// ExtractFS copies regular files and directories from `source` into
// `destination`. It skips entries where `IsIgnored` returns true.
func ExtractFS(source fs.FS, destination string) error {
	if err := os.MkdirAll(destination, directoryMode); err != nil {
		return fmt.Errorf("cannot create %s: %w", destination, err)
	}
	return fs.WalkDir(source, ".", func(
		name string, entry fs.DirEntry, err error,
	) error {
		if err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if IsIgnored(entry.Name()) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		target := filepath.Join(destination, filepath.FromSlash(name))
		if entry.IsDir() {
			if err := os.MkdirAll(target, directoryMode); err != nil {
				return fmt.Errorf("cannot create %s: %w", target, err)
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		return copyFile(source, name, target)
	})
}

func copyFile(source fs.FS, name, target string) error {
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, directoryMode); err != nil {
		return fmt.Errorf("cannot create %s: %w", parent, err)
	}
	reader, err := source.Open(name)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", name, err)
	}
	defer reader.Close()
	writer, err := os.OpenFile(
		target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fileMode)
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", target, err)
	}
	if _, err := io.Copy(writer, reader); err != nil {
		writer.Close()
		return fmt.Errorf("cannot write %s: %w", target, err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("cannot write %s: %w", target, err)
	}
	return nil
}
