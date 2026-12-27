//go:build linux

package rootfs

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/ocilayout"
)

type deferredDirMeta struct {
	path    string
	uid     int
	gid     int
	mode    uint32
	modTime time.Time
	xattrs  map[string][]byte
}

func Run(arguments []string, stderr io.Writer) int {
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

// packRootfs formats `rootfs.ext4` in `workDir` to avoid random `mkfs.ext4`
// I/O over virtiofs. It then copies only allocated extents to `outputPath`.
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

	tarStream, closeStream, err := openLayerTarStream(file)
	if err != nil {
		return err
	}
	defer closeStream()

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
				dirs = append(dirs, deferredDirFromHeader(rootfsDir, hdr, extractTarXattrs(hdr)))
			}
			continue
		}

		base := path.Base(clean)
		relDir := path.Dir(clean)
		parent, err := resolveDirInRoot(rootfsDir, relDir)
		if err != nil {
			return fmt.Errorf("resolve parent %s: %w", relDir, err)
		}
		if handled, err := applyWhiteout(parent, base); err != nil {
			return err
		} else if handled {
			continue
		}

		dst := filepath.Join(parent, base)
		mode := uint32(hdr.Mode & 0o7777)
		xattrs := extractTarXattrs(hdr)

		switch hdr.Typeflag {
		case tar.TypeDir:
			if meta, ok, err := extractTarDir(rootfsDir, dst, hdr, xattrs); err != nil {
				return err
			} else if ok {
				dirs = append(dirs, meta)
			}
		case tar.TypeReg:
			if err := extractTarReg(dst, tr, hdr, mode, xattrs); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := extractTarSymlink(dst, hdr); err != nil {
				return err
			}
		case tar.TypeLink:
			if err := extractTarLink(rootfsDir, dst, hdr.Linkname); err != nil {
				return err
			}
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			if err := extractTarDevice(dst, hdr, mode); err != nil {
				return err
			}
		}
	}

	applyDeferredDirs(dirs)
	return nil
}

func deferredDirFromHeader(dirPath string, hdr *tar.Header,
	xattrs map[string][]byte) deferredDirMeta {
	return deferredDirMeta{
		path:    dirPath,
		uid:     hdr.Uid,
		gid:     hdr.Gid,
		mode:    uint32(hdr.Mode & 0o7777),
		modTime: hdr.ModTime,
		xattrs:  xattrs,
	}
}

func extractTarDir(rootfsDir, dst string, hdr *tar.Header,
	xattrs map[string][]byte) (deferredDirMeta, bool, error) {
	if info, statErr := os.Lstat(dst); statErr == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			// Usr-merge symlinks such as `/bin` stay symlinks when a later
			// layer emits a directory entry.
			if _, ok := resolveExistingSymlinkDir(rootfsDir, dst); ok {
				return deferredDirMeta{}, false, nil
			}
		}
		if !info.IsDir() {
			if err := os.RemoveAll(dst); err != nil {
				return deferredDirMeta{}, false, err
			}
		}
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return deferredDirMeta{}, false, err
	}
	return deferredDirFromHeader(dst, hdr, xattrs), true, nil
}

func extractTarReg(dst string, r io.Reader, hdr *tar.Header, mode uint32,
	xattrs map[string][]byte) error {
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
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
	return nil
}

func extractTarSymlink(dst string, hdr *tar.Header) error {
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.Symlink(hdr.Linkname, dst); err != nil {
		return err
	}
	_ = unix.Lchown(dst, hdr.Uid, hdr.Gid)
	applyModTime(dst, hdr.ModTime)
	return nil
}

func extractTarLink(rootfsDir, dst, linkname string) error {
	linkClean, ok := cleanOCITarPath(linkname)
	if !ok || linkClean == "." {
		return nil
	}
	linkParent, err := resolveExistingDirInRoot(rootfsDir, path.Dir(linkClean))
	if err != nil {
		return fmt.Errorf("resolve hardlink parent %s: %w", linkClean, err)
	}
	target := filepath.Join(linkParent, path.Base(linkClean))
	targetInfo, err := os.Lstat(target)
	if err != nil {
		return err
	}
	if dstInfo, err := os.Lstat(dst); err == nil &&
		os.SameFile(dstInfo, targetInfo) {
		return nil
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return os.Link(target, dst)
}

func extractTarDevice(dst string, hdr *tar.Header, mode uint32) error {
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
	if err := unix.Mknod(dst, devType|mode, int(dev)); err != nil {
		if errors.Is(err, unix.EPERM) {
			return nil
		}
		return err
	}
	_ = unix.Lchown(dst, hdr.Uid, hdr.Gid)
	_ = unix.Chmod(dst, mode)
	applyModTime(dst, hdr.ModTime)
	return nil
}

// applyDeferredDirs sets directory metadata deepest-first so read-only
// directories do not block extracting children and child creation does not
// clobber mtime.
func applyDeferredDirs(dirs []deferredDirMeta) {
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		_ = unix.Lchown(d.path, d.uid, d.gid)
		_ = unix.Chmod(d.path, d.mode)
		applyXattrs(d.path, d.xattrs)
		applyModTime(d.path, d.modTime)
	}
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
	_ = unix.UtimesNanoAt(unix.AT_FDCWD, dst, []unix.Timespec{ts, ts},
		unix.AT_SYMLINK_NOFOLLOW)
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
			if errors.Is(err, unix.ENOENT) {
				return nil
			}
			return err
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
