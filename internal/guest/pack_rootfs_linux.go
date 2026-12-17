//go:build linux

package guest

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/isolator/ocilayout"
)

const (
	whiteoutPrefix = ".wh."
	whiteoutOpaque = ".wh..wh..opq"
	xattrPAXPrefix = "SCHILY.xattr."
)

type deferredDirMeta struct {
	path    string
	uid     int
	gid     int
	mode    uint32
	modTime time.Time
	xattrs  map[string][]byte
}

// runPackRootfs unpacks an OCI layout directly into a local ext4 working
// directory, formats `rootfs.ext4` locally (avoiding random `mkfs.ext4` I/O
// over virtiofs), and sparse-copies only allocated extents to the output path.
func runPackRootfs(arguments []string, stderr io.Writer) int {
	if len(arguments) != 3 {
		fmt.Fprintln(stderr, "usage: prison-guest pack-rootfs <oci-layout> <work-dir> <output-ext4>")
		return 2
	}
	layoutDir, workDir, outputPath := arguments[0], arguments[1], arguments[2]
	if err := packRootfs(layoutDir, workDir, outputPath, stderr); err != nil {
		fmt.Fprintf(stderr, "prison-guest: pack-rootfs: %v\n", err)
		return 1
	}
	return 0
}

func packRootfs(layoutDir, workDir, outputPath string, stderr io.Writer) error {
	rootfsDir := filepath.Join(workDir, "rootfs")
	if err := os.MkdirAll(rootfsDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", rootfsDir, err)
	}
	if err := unpackOCILayout(layoutDir, rootfsDir); err != nil {
		return err
	}

	sizeBytes, err := measureDirectoryBytes(rootfsDir)
	if err != nil {
		return fmt.Errorf("measure rootfs: %w", err)
	}
	sizeMiB := sizeBytes/(1<<20) + 1
	diskBytes := (sizeMiB*13/10 + 512) << 20

	localDisk := filepath.Join(workDir, "rootfs.ext4")
	diskFile, err := os.OpenFile(localDisk, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create %s: %w", localDisk, err)
	}
	if err := diskFile.Truncate(diskBytes); err != nil {
		diskFile.Close()
		return fmt.Errorf("size %s: %w", localDisk, err)
	}
	if err := diskFile.Close(); err != nil {
		return err
	}

	mkfs := exec.Command("mkfs.ext4", "-q", "-F", "-d", rootfsDir, localDisk)
	mkfs.Stdout = stderr
	mkfs.Stderr = stderr
	if err := mkfs.Run(); err != nil {
		return fmt.Errorf("mkfs.ext4: %w", err)
	}

	if err := copySparseFile(localDisk, outputPath, diskBytes); err != nil {
		return fmt.Errorf("copy sparse ext4 to %s: %w", outputPath, err)
	}
	return nil
}

func unpackOCILayout(layoutDir, rootfsDir string) error {
	manifest, err := ocilayout.ReadManifest(layoutDir)
	if err != nil {
		return err
	}
	for i, layer := range manifest.Layers {
		blobPath, err := ocilayout.BlobPath(layoutDir, layer.Digest)
		if err != nil {
			return fmt.Errorf("layer %d: %w", i, err)
		}
		if err := applyOCILayer(blobPath, rootfsDir); err != nil {
			return fmt.Errorf("layer %d (%s): %w", i, layer.Digest, err)
		}
	}
	return nil
}

func applyOCILayer(blobPath, rootfsDir string) error {
	file, err := os.Open(blobPath)
	if err != nil {
		return err
	}
	defer file.Close()

	buffered := bufio.NewReaderSize(file, 256*1024)
	var tarStream io.Reader = buffered
	magic, peekErr := buffered.Peek(2)
	if peekErr == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(buffered)
		if err != nil {
			return err
		}
		defer gz.Close()
		tarStream = gz
	}

	tr := tar.NewReader(tarStream)
	var dirs []deferredDirMeta
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		clean, ok := cleanOCITarPath(hdr.Name)
		if !ok {
			continue
		}
		if clean == "." {
			if hdr.Typeflag == tar.TypeDir {
				dirs = append(dirs, deferredDirMeta{
					path:    rootfsDir,
					uid:     hdr.Uid,
					gid:     hdr.Gid,
					mode:    uint32(hdr.Mode & 0o7777),
					modTime: hdr.ModTime,
					xattrs:  extractTarXattrs(hdr),
				})
			}
			continue
		}

		base := path.Base(clean)
		relDir := path.Dir(clean)
		parent, err := resolveDirInRoot(rootfsDir, relDir)
		if err != nil {
			return fmt.Errorf("resolve parent %s: %w", relDir, err)
		}
		if base == whiteoutOpaque {
			if err := clearDirectory(parent); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(base, whiteoutPrefix) {
			victim := filepath.Join(parent, strings.TrimPrefix(base, whiteoutPrefix))
			if err := os.RemoveAll(victim); err != nil {
				return err
			}
			continue
		}

		dst := filepath.Join(parent, base)
		mode := uint32(hdr.Mode & 0o7777)
		xattrs := extractTarXattrs(hdr)

		switch hdr.Typeflag {
		case tar.TypeDir:
			if info, statErr := os.Lstat(dst); statErr == nil {
				if info.Mode()&fs.ModeSymlink != 0 {
					// Preserve usr-merge / directory symlinks (e.g. `/bin -> usr/bin`,
					// `/var/run -> /run`) when a later layer emits a directory entry.
					if targetDir, ok := resolveExistingSymlinkDir(rootfsDir, dst); ok {
						_ = os.MkdirAll(targetDir, 0o755)
						continue
					}
				}
				if !info.IsDir() {
					if err := os.RemoveAll(dst); err != nil {
						return err
					}
				}
			}
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
			dirs = append(dirs, deferredDirMeta{
				path:    dst,
				uid:     hdr.Uid,
				gid:     hdr.Gid,
				mode:    mode,
				modTime: hdr.ModTime,
				xattrs:  xattrs,
			})

		case tar.TypeReg, tar.TypeRegA:
			if err := os.RemoveAll(dst); err != nil {
				return err
			}
			out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			_ = unix.Lchown(dst, hdr.Uid, hdr.Gid)
			if err := unix.Chmod(dst, mode); err != nil {
				return err
			}
			applyXattrs(dst, xattrs)
			applyModTime(dst, hdr.ModTime)

		case tar.TypeSymlink:
			if err := os.RemoveAll(dst); err != nil {
				return err
			}
			if err := os.Symlink(hdr.Linkname, dst); err != nil {
				return err
			}
			_ = unix.Lchown(dst, hdr.Uid, hdr.Gid)
			applyModTime(dst, hdr.ModTime)

		case tar.TypeLink:
			linkClean, ok := cleanOCITarPath(hdr.Linkname)
			if !ok || linkClean == "." {
				continue
			}
			linkParent, err := resolveDirInRoot(rootfsDir, path.Dir(linkClean))
			if err != nil {
				return fmt.Errorf("resolve hardlink parent %s: %w", linkClean, err)
			}
			target := filepath.Join(linkParent, path.Base(linkClean))
			if err := os.RemoveAll(dst); err != nil {
				return err
			}
			if err := os.Link(target, dst); err != nil {
				return err
			}

		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			if err := os.RemoveAll(dst); err != nil {
				return err
			}
			var devType uint32
			switch hdr.Typeflag {
			case tar.TypeChar:
				devType = unix.S_IFCHR
			case tar.TypeBlock:
				devType = unix.S_IFBLK
			case tar.TypeFifo:
				devType = unix.S_IFIFO
			}
			dev := unix.Mkdev(uint32(hdr.Devmajor), uint32(hdr.Devminor))
			if err := unix.Mknod(dst, devType|mode, int(dev)); err != nil && !errors.Is(err, unix.EPERM) {
				return err
			}
			_ = unix.Lchown(dst, hdr.Uid, hdr.Gid)
			_ = unix.Chmod(dst, mode)
			applyModTime(dst, hdr.ModTime)
		}
	}

	// Apply directory metadata deepest-first so read-only directories do not
	// block extracting their children and child creation does not clobber mtime.
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		_ = unix.Lchown(d.path, d.uid, d.gid)
		_ = unix.Chmod(d.path, d.mode)
		applyXattrs(d.path, d.xattrs)
		applyModTime(d.path, d.modTime)
	}
	return nil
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

// resolveDirInRoot resolves a relative directory path strictly inside `root`,
// following any symlink components relative to `root` (matching chroot/OCI
// extraction semantics for usr-merge `/bin -> usr/bin` and `/var/run -> /run`)
// and creating missing directories along the way.
func resolveDirInRoot(root, relDir string) (string, error) {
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
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", false
	}
	resolved, err := resolveDirInRoot(root, filepath.ToSlash(rel))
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

func applyXattrs(dst string, xattrs map[string][]byte) {
	for name, val := range xattrs {
		_ = unix.Lsetxattr(dst, name, val, 0)
	}
}

func applyModTime(dst string, modTime time.Time) {
	if modTime.IsZero() {
		return
	}
	ts := unix.NsecToTimespec(modTime.UnixNano())
	_ = unix.UtimesNanoAt(unix.AT_FDCWD, dst, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
}

func measureDirectoryBytes(root string) (int64, error) {
	type inodeKey struct {
		dev uint64
		ino uint64
	}
	seen := map[inodeKey]bool{}
	var total int64
	err := filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return nil
		}
		key := inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
		if seen[key] {
			return nil
		}
		seen[key] = true
		total += st.Size
		return nil
	})
	return total, err
}

// copySparseFile copies `srcPath` to `dstPath` using `SEEK_DATA` / `SEEK_HOLE`
// so unallocated ext4 blocks stay sparse holes on the host filesystem.
func copySparseFile(srcPath, dstPath string, totalSize int64) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := dst.Truncate(totalSize); err != nil {
		dst.Close()
		os.Remove(dstPath)
		return err
	}

	srcFD := int(src.Fd())
	buf := make([]byte, 1<<20) // 1 MiB sequential chunks over virtiofs
	var offset int64
	for offset < totalSize {
		dataStart, err := unix.Seek(srcFD, offset, unix.SEEK_DATA)
		if err != nil {
			if errors.Is(err, unix.ENXIO) {
				break
			}
			// Fallback to full sequential copy if SEEK_DATA is unsupported.
			if _, seekErr := src.Seek(0, io.SeekStart); seekErr != nil {
				dst.Close()
				return seekErr
			}
			if _, seekErr := dst.Seek(0, io.SeekStart); seekErr != nil {
				dst.Close()
				return seekErr
			}
			if _, copyErr := io.CopyBuffer(dst, src, buf); copyErr != nil {
				dst.Close()
				return copyErr
			}
			return dst.Close()
		}
		holeStart, err := unix.Seek(srcFD, dataStart, unix.SEEK_HOLE)
		if err != nil {
			holeStart = totalSize
		}
		if holeStart > totalSize {
			holeStart = totalSize
		}
		remaining := holeStart - dataStart
		pos := dataStart
		for remaining > 0 {
			chunk := int64(len(buf))
			if remaining < chunk {
				chunk = remaining
			}
			n, readErr := src.ReadAt(buf[:chunk], pos)
			if n > 0 {
				if _, writeErr := dst.WriteAt(buf[:n], pos); writeErr != nil {
					dst.Close()
					return writeErr
				}
				pos += int64(n)
				remaining -= int64(n)
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					break
				}
				dst.Close()
				return readErr
			}
		}
		offset = holeStart
	}
	return dst.Close()
}
