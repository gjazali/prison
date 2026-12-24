package guest

import (
	"archive/tar"
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"prison/internal/machine"
)

const (
	maxSymlinkTargetBytes = 4096
	maxSymlinkHops        = 40
	maxSymlinkSteps       = 4096
)

type ingestDirMeta struct {
	mode    fs.FileMode
	modTime time.Time
}

type archiveExtractor struct {
	root         *os.Root
	maxBytes     int64
	maxEntries   int
	writtenBytes int64
	entries      int
	deferredDirs map[string]ingestDirMeta
	symlinks     map[string]struct{}
}

func newArchiveExtractor(root *os.Root, maxBytes int64,
	maxEntries int) *archiveExtractor {
	return &archiveExtractor{
		root:         root,
		maxBytes:     maxBytes,
		maxEntries:   maxEntries,
		deferredDirs: map[string]ingestDirMeta{},
		symlinks:     map[string]struct{}{},
	}
}

func ingestTar(destRoot *os.Root, reader io.Reader, format string,
	options ingestOptions) (machine.IngestResult, error) {
	return ingestArchive(destRoot, format, options,
		func(extractor *archiveExtractor) error {
			return extractor.extractTar(reader)
		})
}

func ingestZip(destRoot *os.Root, readerAt io.ReaderAt, size int64,
	options ingestOptions) (machine.IngestResult, error) {
	return ingestArchive(destRoot, "zip", options,
		func(extractor *archiveExtractor) error {
			return extractor.extractZip(readerAt, size)
		})
}

func ingestSingleFileStream(destRoot *os.Root, reader io.Reader,
	targetName string, maxBytes int64, finish func() error) (int64, error) {
	if err := ensureDestinationAbsent(destRoot, targetName); err != nil {
		return 0, err
	}
	workDir, err := createTempDir(destRoot, ".prison-ingest-work-")
	if err != nil {
		return 0, fmt.Errorf("create extraction directory: %w", err)
	}
	defer removeAllWritable(destRoot, workDir)

	workRoot, err := destRoot.OpenRoot(workDir)
	if err != nil {
		return 0, fmt.Errorf("open extraction directory: %w", err)
	}
	file, err := workRoot.OpenFile(targetName,
		os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		_ = workRoot.Close()
		return 0, fmt.Errorf("create %q: %w", targetName, err)
	}
	written, copyErr := io.Copy(file, io.LimitReader(reader, maxBytes+1))
	closeErr := file.Close()
	_ = workRoot.Close()
	if copyErr != nil {
		return 0, fmt.Errorf("decompress %q: %w", targetName, copyErr)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("close %q: %w", targetName, closeErr)
	}
	if written > maxBytes {
		return 0, fmt.Errorf("decompressed file exceeds limit of %d bytes",
			maxBytes)
	}
	if finish != nil {
		if err := finish(); err != nil {
			return 0, err
		}
	}
	if err := destRoot.Rename(workDir+"/"+targetName, targetName); err != nil {
		return 0, fmt.Errorf("place %q: %w", targetName, err)
	}
	return written, nil
}

func ingestArchive(destRoot *os.Root, format string, options ingestOptions,
	extract func(*archiveExtractor) error) (machine.IngestResult, error) {
	workDir, err := createTempDir(destRoot, ".prison-ingest-work-")
	if err != nil {
		return machine.IngestResult{}, fmt.Errorf("create extraction directory: %w",
			err)
	}
	defer removeAllWritable(destRoot, workDir)

	workRoot, err := destRoot.OpenRoot(workDir)
	if err != nil {
		return machine.IngestResult{}, fmt.Errorf("open extraction directory: %w", err)
	}
	defer workRoot.Close()

	extractor := newArchiveExtractor(workRoot, options.MaxBytes,
		options.MaxEntries)
	if err := extract(extractor); err != nil {
		return machine.IngestResult{}, err
	}
	if err := verifySymlinksWithinRoot(workRoot, extractor.symlinks); err != nil {
		return machine.IngestResult{}, err
	}

	topEntries, err := readRootDirNames(workRoot)
	if err != nil {
		return machine.IngestResult{}, fmt.Errorf("list extracted entries: %w", err)
	}

	unwrapDir := ""
	promoteNames := topEntries
	sourcePrefix := workDir
	if options.Unwrap && len(topEntries) == 1 {
		onlyName := topEntries[0]
		info, err := workRoot.Lstat(onlyName)
		if err != nil {
			return machine.IngestResult{}, fmt.Errorf("stat %q: %w", onlyName, err)
		}
		if info.Mode().IsDir() {
			unwrapRoot, err := workRoot.OpenRoot(onlyName)
			if err != nil {
				return machine.IngestResult{}, fmt.Errorf("open %q: %w", onlyName, err)
			}
			stripped := stripSymlinkPrefix(extractor.symlinks, onlyName)
			verifyErr := verifySymlinksWithinRoot(unwrapRoot, stripped)
			var children []string
			if verifyErr == nil {
				children, verifyErr = readRootDirNames(unwrapRoot)
			}
			_ = unwrapRoot.Close()
			if verifyErr != nil {
				return machine.IngestResult{}, verifyErr
			}
			unwrapDir = onlyName
			promoteNames = children
			sourcePrefix = workDir + "/" + onlyName
		}
	}

	if err := workRoot.Close(); err != nil {
		return machine.IngestResult{}, fmt.Errorf("close extraction directory: %w",
			err)
	}

	for _, name := range promoteNames {
		if err := ensureDestinationAbsent(destRoot, name); err != nil {
			return machine.IngestResult{}, err
		}
	}
	for _, name := range promoteNames {
		if err := destRoot.Rename(sourcePrefix+"/"+name, name); err != nil {
			return machine.IngestResult{}, fmt.Errorf("place %q: %w", name, err)
		}
	}

	// Apply final directory modes after moving entries so an unprivileged user
	// can rename read-only directories.
	if err := applyIngestDirMetadata(destRoot, extractor.deferredDirs,
		unwrapDir); err != nil {
		return machine.IngestResult{}, err
	}

	return machine.IngestResult{
		Format:    format,
		Entries:   extractor.entries,
		Bytes:     extractor.writtenBytes,
		Unwrapped: unwrapDir != "",
	}, nil
}

func (e *archiveExtractor) countEntry() error {
	e.entries++
	if e.entries > e.maxEntries {
		return fmt.Errorf("archive exceeds limit of %d entries", e.maxEntries)
	}
	return nil
}

func (e *archiveExtractor) extractTar(reader io.Reader) error {
	tarReader := tar.NewReader(reader)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			if err := e.countEntry(); err != nil {
				return err
			}
			continue
		}
		if err := e.countEntry(); err != nil {
			return err
		}
		cleaned, err := cleanArchivePath(header.Name)
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if cleaned == "." {
				continue
			}
			mode := safeDirMode(fs.FileMode(header.Mode))
			if err := e.writeDir(cleaned, mode, header.ModTime); err != nil {
				return err
			}
		case tar.TypeReg:
			if cleaned == "." {
				return fmt.Errorf("invalid archive path %q", header.Name)
			}
			if header.Size < 0 {
				return fmt.Errorf("negative file size for %q", cleaned)
			}
			if header.Size > e.maxBytes-e.writtenBytes {
				return fmt.Errorf("extracted size exceeds limit of %d bytes",
					e.maxBytes)
			}
			mode := safeFileMode(fs.FileMode(header.Mode))
			if err := e.writeRegularFile(cleaned, tarReader, mode,
				header.ModTime); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if cleaned == "." {
				return fmt.Errorf("invalid archive path %q", header.Name)
			}
			if err := e.writeSymlink(cleaned, header.Linkname); err != nil {
				return err
			}
		case tar.TypeLink:
			if cleaned == "." {
				return fmt.Errorf("invalid archive path %q", header.Name)
			}
			if err := e.writeHardlink(cleaned, header.Linkname); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported tar entry type %q for %q",
				header.Typeflag, cleaned)
		}
	}
}

func (e *archiveExtractor) extractZip(readerAt io.ReaderAt,
	size int64) error {
	zipReader, err := zip.NewReader(readerAt, size)
	if err != nil {
		return fmt.Errorf("open zip archive: %w", err)
	}
	if len(zipReader.File) > e.maxEntries {
		return fmt.Errorf("archive exceeds limit of %d entries", e.maxEntries)
	}
	for _, entry := range zipReader.File {
		if err := e.countEntry(); err != nil {
			return err
		}
		cleaned, err := cleanArchivePath(entry.Name)
		if err != nil {
			return err
		}
		mode := entry.Mode()
		unsupported := fs.ModeDevice | fs.ModeCharDevice | fs.ModeNamedPipe |
			fs.ModeSocket | fs.ModeIrregular
		if mode&unsupported != 0 {
			return fmt.Errorf("unsupported zip entry type for %q", cleaned)
		}
		switch {
		case mode&fs.ModeSymlink != 0:
			if cleaned == "." {
				return fmt.Errorf("invalid archive path %q", entry.Name)
			}
			target, err := readZipSymlinkTarget(entry)
			if err != nil {
				return err
			}
			if err := e.writeSymlink(cleaned, target); err != nil {
				return err
			}
		case mode.IsDir() || strings.HasSuffix(entry.Name, "/"):
			if cleaned == "." {
				continue
			}
			dirMode := zipDirMode(entry)
			if err := e.writeDir(cleaned, dirMode, entry.Modified); err != nil {
				return err
			}
		default:
			if cleaned == "." {
				return fmt.Errorf("invalid archive path %q", entry.Name)
			}
			rc, err := entry.Open()
			if err != nil {
				return fmt.Errorf("open zip entry %q: %w", cleaned, err)
			}
			fileMode := zipFileMode(entry)
			writeErr := e.writeRegularFile(cleaned, rc, fileMode,
				entry.Modified)
			closeErr := rc.Close()
			if writeErr != nil {
				return writeErr
			}
			if closeErr != nil {
				return fmt.Errorf("close zip entry %q: %w", cleaned, closeErr)
			}
		}
	}
	return nil
}

func (e *archiveExtractor) ensureParentDirs(relPath string) error {
	parent := path.Dir(relPath)
	if parent == "." {
		return nil
	}
	parts := strings.Split(parent, "/")
	current := ""
	for _, part := range parts {
		if current == "" {
			current = part
		} else {
			current += "/" + part
		}
		info, err := e.root.Lstat(current)
		if err == nil {
			if !info.Mode().IsDir() {
				return fmt.Errorf("parent path %q is not a directory", current)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat directory %q: %w", current, err)
		}
		if err := e.root.Mkdir(current, 0o700); err != nil {
			return fmt.Errorf("create directory %q: %w", current, err)
		}
		if _, exists := e.deferredDirs[current]; !exists {
			e.deferredDirs[current] = ingestDirMeta{mode: 0o755}
		}
	}
	return nil
}

func (e *archiveExtractor) writeDir(relPath string, mode fs.FileMode,
	modTime time.Time) error {
	if err := e.ensureParentDirs(relPath); err != nil {
		return err
	}
	info, err := e.root.Lstat(relPath)
	if err == nil {
		if !info.Mode().IsDir() {
			return fmt.Errorf("cannot replace %q with a directory", relPath)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := e.root.Mkdir(relPath, 0o700); err != nil {
			return fmt.Errorf("create directory %q: %w", relPath, err)
		}
	} else {
		return fmt.Errorf("stat directory %q: %w", relPath, err)
	}
	e.deferredDirs[relPath] = ingestDirMeta{mode: mode, modTime: modTime}
	return nil
}

func (e *archiveExtractor) removeExistingNonDir(relPath string) error {
	info, err := e.root.Lstat(relPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %q: %w", relPath, err)
	}
	if info.Mode().IsDir() {
		return fmt.Errorf("cannot replace directory %q with a file", relPath)
	}
	if err := e.root.Remove(relPath); err != nil {
		return fmt.Errorf("replace %q: %w", relPath, err)
	}
	delete(e.symlinks, relPath)
	return nil
}

func (e *archiveExtractor) writeRegularFile(relPath string, reader io.Reader,
	mode fs.FileMode, modTime time.Time) error {
	if err := e.ensureParentDirs(relPath); err != nil {
		return err
	}
	if err := e.removeExistingNonDir(relPath); err != nil {
		return err
	}
	file, err := e.root.OpenFile(relPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL,
		0o600)
	if err != nil {
		return fmt.Errorf("create %q: %w", relPath, err)
	}
	remaining := e.maxBytes - e.writtenBytes
	written, copyErr := io.Copy(file, io.LimitReader(reader, remaining+1))
	if copyErr != nil {
		_ = file.Close()
		return fmt.Errorf("write %q: %w", relPath, copyErr)
	}
	if written > remaining {
		_ = file.Close()
		return fmt.Errorf("extracted size exceeds limit of %d bytes",
			e.maxBytes)
	}
	e.writtenBytes += written
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return fmt.Errorf("set permissions on %q: %w", relPath, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close %q: %w", relPath, err)
	}
	if !modTime.IsZero() {
		_ = e.root.Chtimes(relPath, modTime, modTime)
	}
	return nil
}

func (e *archiveExtractor) writeSymlink(relPath, target string) error {
	if err := validateSymlinkTarget(relPath, target); err != nil {
		return err
	}
	if err := e.ensureParentDirs(relPath); err != nil {
		return err
	}
	if err := e.removeExistingNonDir(relPath); err != nil {
		return err
	}
	if err := e.root.Symlink(target, relPath); err != nil {
		return fmt.Errorf("create symlink %q: %w", relPath, err)
	}
	e.symlinks[relPath] = struct{}{}
	return nil
}

func (e *archiveExtractor) writeHardlink(relPath, rawTarget string) error {
	target, err := cleanArchivePath(rawTarget)
	if err != nil {
		return fmt.Errorf("invalid hardlink target %q for %q: %w", rawTarget,
			relPath, err)
	}
	if target == "." {
		return fmt.Errorf("invalid hardlink target %q for %q", rawTarget,
			relPath)
	}
	if target == relPath {
		return fmt.Errorf("hardlink %q cannot reference itself", relPath)
	}
	if err := verifyRealParents(e.root, target); err != nil {
		return fmt.Errorf("hardlink target %q for %q: %w", target, relPath, err)
	}
	info, err := e.root.Lstat(target)
	if err != nil {
		return fmt.Errorf("hardlink target %q for %q: %w", target, relPath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("hardlink target %q is not a regular file", target)
	}
	if err := e.ensureParentDirs(relPath); err != nil {
		return err
	}
	if err := e.removeExistingNonDir(relPath); err != nil {
		return err
	}
	if err := e.root.Link(target, relPath); err != nil {
		return fmt.Errorf("create hardlink %q to %q: %w", relPath, target, err)
	}
	return nil
}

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

func readZipSymlinkTarget(entry *zip.File) (string, error) {
	rc, err := entry.Open()
	if err != nil {
		return "", fmt.Errorf("open zip symlink %q: %w", entry.Name, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxSymlinkTargetBytes+1))
	if err != nil {
		return "", fmt.Errorf("read zip symlink %q: %w", entry.Name, err)
	}
	if len(data) > maxSymlinkTargetBytes {
		return "", fmt.Errorf("zip symlink %q target is too long", entry.Name)
	}
	return string(data), nil
}

func safeFileMode(mode fs.FileMode) fs.FileMode {
	perm := mode & fs.ModePerm
	if perm == 0 {
		return 0o644
	}
	return perm
}

func safeDirMode(mode fs.FileMode) fs.FileMode {
	perm := mode & fs.ModePerm
	if perm == 0 {
		return 0o755
	}
	return perm
}

func zipFileMode(entry *zip.File) fs.FileMode {
	if entry.ExternalAttrs == 0 {
		return 0o644
	}
	return safeFileMode(entry.Mode())
}

func zipDirMode(entry *zip.File) fs.FileMode {
	if entry.ExternalAttrs == 0 {
		return 0o755
	}
	return safeDirMode(entry.Mode())
}

func readRootDirNames(root *os.Root) ([]string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, readErr := dir.ReadDir(-1)
	closeErr := dir.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names, nil
}

func ensureDestinationAbsent(root *os.Root, name string) error {
	if _, err := root.Lstat(name); err == nil {
		return fmt.Errorf("destination %q exists", name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat destination %q: %w", name, err)
	}
	return nil
}

func applyIngestDirMetadata(destRoot *os.Root, dirs map[string]ingestDirMeta,
	unwrapDir string) error {
	type dirUpdate struct {
		path string
		meta ingestDirMeta
	}
	updates := make([]dirUpdate, 0, len(dirs))
	leading := unwrapDir + "/"
	for dirPath, meta := range dirs {
		finalPath := dirPath
		if unwrapDir != "" {
			if dirPath == unwrapDir {
				continue
			}
			rel, ok := strings.CutPrefix(dirPath, leading)
			if !ok || rel == "" {
				continue
			}
			finalPath = rel
		}
		updates = append(updates, dirUpdate{path: finalPath, meta: meta})
	}
	sort.Slice(updates, func(i, j int) bool {
		di := strings.Count(updates[i].path, "/")
		dj := strings.Count(updates[j].path, "/")
		if di != dj {
			return di > dj
		}
		return updates[i].path > updates[j].path
	})
	for _, update := range updates {
		info, err := destRoot.Lstat(update.path)
		if err != nil {
			return fmt.Errorf("stat directory %q: %w", update.path, err)
		}
		if !info.Mode().IsDir() {
			continue
		}
		if !update.meta.modTime.IsZero() {
			_ = destRoot.Chtimes(update.path, update.meta.modTime,
				update.meta.modTime)
		}
		if err := destRoot.Chmod(update.path, update.meta.mode); err != nil {
			return fmt.Errorf("set permissions on directory %q: %w",
				update.path, err)
		}
	}
	return nil
}

func removeAllWritable(root *os.Root, target string) {
	if err := root.RemoveAll(target); err == nil {
		return
	}
	makeTreeWritable(root, target)
	_ = root.RemoveAll(target)
}

func makeTreeWritable(root *os.Root, relPath string) {
	info, err := root.Lstat(relPath)
	if err != nil || !info.Mode().IsDir() {
		return
	}
	_ = root.Chmod(relPath, 0o700)
	dir, err := root.Open(relPath)
	if err != nil {
		return
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return
	}
	for _, entry := range entries {
		makeTreeWritable(root, relPath+"/"+entry.Name())
	}
}
