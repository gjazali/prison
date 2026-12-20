package session

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

func validateLocalDirectorySource(dir string) (string, error) {
	realPath, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %s: %w", dir, err)
	}
	realPath = filepath.Clean(realPath)
	if realPath == string(filepath.Separator) {
		return "", fmt.Errorf("cannot copy / into a box")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		homeForms := []string{filepath.Clean(home)}
		if resolvedHome, err := filepath.EvalSymlinks(home); err == nil {
			homeForms = append(homeForms, filepath.Clean(resolvedHome))
		}
		for _, candidate := range homeForms {
			if realPath == candidate {
				return "", fmt.Errorf(
					"cannot copy the home directory %s into a box", realPath)
			}
		}
	}
	return realPath, nil
}

func (s *Session) ingestLocalFile(ctx context.Context,
	spec *SourceSpec) (*IngestResult, error) {
	file, err := os.Open(spec.Location)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", spec.Location, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("cannot inspect %s: %w", spec.Location, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", spec.Location)
	}

	s.Console().Progress("ingesting %s", filepath.Base(spec.Location))
	return s.execGuestIngest(ctx, file, guestIngestOptions{
		Filename:  filepath.Base(spec.Location),
		NoExtract: !spec.Extract && !spec.Unwrap,
		Unwrap:    spec.Unwrap,
	})
}

func (s *Session) ingestLocalDirectory(ctx context.Context,
	spec *SourceSpec) (*IngestResult, error) {
	var shadowPaths []string
	if !s.IsHostlessProject() && spec.Location == s.Directory {
		shadowPaths = s.ConfiguredShadowPaths()
	}

	s.Console().Progress("copying %s into %s", spec.Location, WorkspaceDir)
	pipeReader, pipeWriter := io.Pipe()
	writeErrCh := make(chan error, 1)
	go func() {
		err := streamDirectoryTar(ctx, spec.Location, shadowPaths,
			s.Console().Warn, pipeWriter)
		_ = pipeWriter.CloseWithError(err)
		writeErrCh <- err
	}()

	result, execErr := s.execGuestIngest(ctx, pipeReader, guestIngestOptions{
		Filename: "workspace.tar",
	})
	_ = pipeReader.Close()
	writeErr := <-writeErrCh

	if writeErr != nil && !errors.Is(writeErr, io.ErrClosedPipe) {
		return nil, fmt.Errorf("cannot archive %s: %w", spec.Location, writeErr)
	}
	if execErr != nil {
		return nil, execErr
	}
	return result, nil
}

func streamDirectoryTar(ctx context.Context, dir string,
	shadowPaths []string, warn func(string, ...any),
	out io.Writer) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer root.Close()

	skipSet := make(map[string]bool, len(shadowPaths))
	for _, shadow := range shadowPaths {
		cleaned := strings.Trim(filepath.ToSlash(shadow), "/")
		if cleaned != "" {
			skipSet[cleaned] = true
		}
	}

	tw := tar.NewWriter(out)
	if err := writeTarDirectory(ctx, root, dir, ".", skipSet, warn, tw); err != nil {
		return err
	}
	return tw.Close()
}

func writeTarDirectory(ctx context.Context, root *os.Root, rootDir,
	relDir string, skipSet map[string]bool, warn func(string, ...any),
	tw *tar.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dirFile, err := root.Open(relDir)
	if err != nil {
		return fmt.Errorf("open directory %s: %w", relDir, err)
	}
	entries, err := dirFile.ReadDir(-1)
	closeErr := dirFile.Close()
	if err != nil {
		return fmt.Errorf("read directory %s: %w", relDir, err)
	}
	if closeErr != nil {
		return fmt.Errorf("close directory %s: %w", relDir, closeErr)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		relPath := name
		if relDir != "." {
			relPath = path.Join(relDir, name)
		}
		if skipSet[relPath] {
			continue
		}
		info, err := root.Lstat(relPath)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", relPath, err)
		}
		mode := info.Mode()
		switch {
		case mode.IsDir():
			header := &tar.Header{
				Typeflag: tar.TypeDir,
				Name:     relPath + "/",
				Mode:     int64(mode.Perm()),
				ModTime:  info.ModTime(),
			}
			if err := tw.WriteHeader(header); err != nil {
				return err
			}
			if err := writeTarDirectory(ctx, root, rootDir, relPath, skipSet,
				warn, tw); err != nil {
				return err
			}
		case mode&os.ModeSymlink != 0:
			target, err := root.Readlink(relPath)
			if err != nil {
				return fmt.Errorf("read symlink %s: %w", relPath, err)
			}
			if !isSafeLocalSymlinkTarget(relPath, target) {
				if warn != nil {
					warn("skipping symlink %s pointing outside %s",
						relPath, rootDir)
				}
				continue
			}
			header := &tar.Header{
				Typeflag: tar.TypeSymlink,
				Name:     relPath,
				Linkname: target,
				Mode:     0o777,
				ModTime:  info.ModTime(),
			}
			if err := tw.WriteHeader(header); err != nil {
				return err
			}
		case mode.IsRegular():
			if err := writeTarRegularFile(root, relPath, tw); err != nil {
				return err
			}
		default:
			// Skip sockets, FIFOs, and device nodes.
		}
	}
	return nil
}

func writeTarRegularFile(root *os.Root, relPath string,
	tw *tar.Writer) error {
	file, err := root.Open(relPath)
	if err != nil {
		return fmt.Errorf("open %s: %w", relPath, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect %s: %w", relPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	header := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     relPath,
		Size:     info.Size(),
		Mode:     int64(info.Mode().Perm()),
		ModTime:  info.ModTime(),
	}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	if info.Size() == 0 {
		return nil
	}
	if _, err := io.CopyN(tw, file, info.Size()); err != nil {
		return fmt.Errorf("copy %s: %w", relPath, err)
	}
	return nil
}

func isSafeLocalSymlinkTarget(relPath, target string) bool {
	if target == "" || strings.HasPrefix(target, "/") {
		return false
	}
	parent := path.Dir(relPath)
	if parent == "." {
		parent = ""
	}
	joined := path.Clean(path.Join(parent, target))
	return joined != ".." && !strings.HasPrefix(joined, "../")
}
