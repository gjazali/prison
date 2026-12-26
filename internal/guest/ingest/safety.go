package ingest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
)

const (
	maxSymlinkHops  = 40
	maxSymlinkSteps = 4096
)

func verifyRealParents(root *os.Root, relPath string) error {
	parent := path.Dir(relPath)
	if parent == "." {
		return nil
	}
	current := ""
	for _, part := range strings.Split(parent, "/") {
		if current == "" {
			current = part
		} else {
			current += "/" + part
		}
		info, err := root.Lstat(current)
		if err != nil {
			return err
		}
		if !info.Mode().IsDir() {
			return fmt.Errorf("parent path %q is not a directory", current)
		}
	}
	return nil
}

func cleanArchivePath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("archive entry has an empty path")
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("archive path contains a NUL byte")
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("archive path %q is absolute", raw)
	}
	for _, segment := range strings.Split(raw, "/") {
		if segment == ".." {
			return "", fmt.Errorf("archive path %q traverses parent directory",
				raw)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." {
		return ".", nil
	}
	if !fs.ValidPath(cleaned) {
		return "", fmt.Errorf("archive path %q is invalid", raw)
	}
	return cleaned, nil
}

func validateSymlinkTarget(linkPath, target string) error {
	if target == "" {
		return fmt.Errorf("symlink %q has an empty target", linkPath)
	}
	if strings.ContainsRune(target, '\x00') {
		return fmt.Errorf("symlink %q target contains a NUL byte", linkPath)
	}
	if strings.HasPrefix(target, "/") {
		return fmt.Errorf("symlink %q points to absolute path %q", linkPath,
			target)
	}
	depth := 0
	if dir := path.Dir(linkPath); dir != "." {
		depth = len(strings.Split(dir, "/"))
	}
	for _, segment := range strings.Split(target, "/") {
		switch segment {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return fmt.Errorf("symlink %q escapes destination via %q",
					linkPath, target)
			}
		default:
			depth++
		}
	}
	return nil
}

func verifySymlinksWithinRoot(root *os.Root,
	symlinks map[string]struct{}) error {
	if len(symlinks) == 0 {
		return nil
	}
	paths := make([]string, 0, len(symlinks))
	for linkPath := range symlinks {
		paths = append(paths, linkPath)
	}
	sort.Strings(paths)
	for _, linkPath := range paths {
		if err := verifySymlinkWithinRoot(root, linkPath); err != nil {
			return err
		}
	}
	return nil
}

func verifySymlinkWithinRoot(root *os.Root, startPath string) error {
	target, err := root.Readlink(startPath)
	if err != nil {
		return fmt.Errorf("read symlink %q: %w", startPath, err)
	}
	if err := validateSymlinkTarget(startPath, target); err != nil {
		return err
	}
	var current []string
	if dir := path.Dir(startPath); dir != "." {
		current = strings.Split(dir, "/")
	}
	remaining := strings.Split(target, "/")
	hops := 0
	steps := 0
	for len(remaining) > 0 {
		steps++
		if steps > maxSymlinkSteps {
			return fmt.Errorf("symlink %q exceeds maximum resolution steps",
				startPath)
		}
		segment := remaining[0]
		remaining = remaining[1:]
		switch segment {
		case "", ".":
			continue
		case "..":
			if len(current) == 0 {
				return fmt.Errorf("symlink %q escapes destination", startPath)
			}
			current = current[:len(current)-1]
			continue
		}
		next := append(current[:len(current):len(current)], segment)
		rel := strings.Join(next, "/")
		info, err := root.Lstat(rel)
		if errors.Is(err, os.ErrNotExist) {
			current = next
			continue
		}
		if err != nil {
			return fmt.Errorf("resolve symlink %q at %q: %w", startPath, rel,
				err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return fmt.Errorf("symlink %q exceeds maximum link depth",
					startPath)
			}
			nextTarget, err := root.Readlink(rel)
			if err != nil {
				return fmt.Errorf("read symlink %q: %w", rel, err)
			}
			if nextTarget == "" || strings.HasPrefix(nextTarget, "/") ||
				strings.ContainsRune(nextTarget, '\x00') {
				return fmt.Errorf("symlink %q resolves to invalid target %q",
					startPath, nextTarget)
			}
			parts := strings.Split(nextTarget, "/")
			remaining = append(parts, remaining...)
			continue
		}
		current = next
	}
	return nil
}

func stripSymlinkPrefix(symlinks map[string]struct{},
	prefix string) map[string]struct{} {
	stripped := make(map[string]struct{}, len(symlinks))
	leading := prefix + "/"
	for linkPath := range symlinks {
		if rel, ok := strings.CutPrefix(linkPath, leading); ok && rel != "" {
			stripped[rel] = struct{}{}
		}
	}
	return stripped
}
