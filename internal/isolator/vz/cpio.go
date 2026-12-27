package vz

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strings"
)

const (
	cpioMagic   = "070701"
	cpioModeDir = 0o040000
	cpioModeReg = 0o100000
	cpioModeLnk = 0o120000
)

// cpioWriter writes SVR4 portable `newc` archives understood by the Linux
// kernel's built-in initramfs unpacker.
type cpioWriter struct {
	w        io.Writer
	nextIno  uint32
	seenDirs map[string]uint32
}

func newCPIOWriter(w io.Writer) *cpioWriter {
	return &cpioWriter{
		w:        w,
		nextIno:  1,
		seenDirs: map[string]uint32{},
	}
}

func normalizeCPIOPath(raw string) string {
	cleaned := path.Clean(strings.TrimLeft(strings.ReplaceAll(raw, "\\", "/"), "/"))
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." || cleaned == ".." || cleaned == "" ||
		strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return cleaned
}

func (c *cpioWriter) writeHeader(
	name string, mode, uid, gid, nlink, filesize uint32,
) error {
	ino := c.nextIno
	c.nextIno++
	if name == "TRAILER!!!" {
		ino = 0
	}
	if uint64(len(name))+1 > math.MaxUint32 {
		return fmt.Errorf("cpio entry name %q is too long", name)
	}
	namesize := uint32(len(name) + 1)
	header := fmt.Sprintf(
		"%s%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x",
		cpioMagic,
		ino,
		mode,
		uid,
		gid,
		nlink,
		uint32(0), // mtime (0 keeps output deterministic)
		filesize,
		uint32(0), // devmajor
		uint32(0), // devminor
		uint32(0), // rdevmajor
		uint32(0), // rdevminor
		namesize,
		uint32(0), // check
	)
	if _, err := io.WriteString(c.w, header); err != nil {
		return err
	}
	if _, err := io.WriteString(c.w, name); err != nil {
		return err
	}
	if _, err := c.w.Write([]byte{0}); err != nil {
		return err
	}
	return c.pad4(110 + int(namesize))
}

func (c *cpioWriter) pad4(written int) error {
	rem := written % 4
	if rem == 0 {
		return nil
	}
	var zeros [4]byte
	_, err := c.w.Write(zeros[:4-rem])
	return err
}

func (c *cpioWriter) ensureParents(entryPath string) error {
	dir := path.Dir(entryPath)
	if dir == "." || dir == "" {
		return nil
	}
	var stack []string
	for dir != "." && dir != "" {
		if _, seen := c.seenDirs[dir]; seen {
			break
		}
		stack = append(stack, dir)
		dir = path.Dir(dir)
	}
	for i := len(stack) - 1; i >= 0; i-- {
		d := stack[i]
		if err := c.WriteDir(d, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func (c *cpioWriter) WriteDir(rawPath string, perm uint32) error {
	name := normalizeCPIOPath(rawPath)
	if name == "" {
		return nil
	}
	mode := perm & 0o7777
	if prevMode, seen := c.seenDirs[name]; seen {
		if prevMode == mode {
			return nil
		}
	} else if err := c.ensureParents(name); err != nil {
		return err
	}
	c.seenDirs[name] = mode
	return c.writeHeader(name, cpioModeDir|mode, 0, 0, 2, 0)
}

func (c *cpioWriter) WriteFile(rawPath string, perm uint32, data []byte) error {
	name := normalizeCPIOPath(rawPath)
	if name == "" {
		return errors.New("empty cpio file path")
	}
	if err := c.ensureParents(name); err != nil {
		return err
	}
	if uint64(len(data)) > math.MaxUint32 {
		return fmt.Errorf("cpio file %s exceeds 4 GiB limit", name)
	}
	if err := c.writeHeader(name, cpioModeReg|(perm&0o7777), 0, 0, 1, uint32(len(data))); err != nil {
		return err
	}
	if len(data) > 0 {
		if _, err := c.w.Write(data); err != nil {
			return err
		}
		if err := c.pad4(len(data)); err != nil {
			return err
		}
	}
	return nil
}

func (c *cpioWriter) WriteFileFromReader(
	rawPath string, perm uint32, size int64, r io.Reader,
) error {
	name := normalizeCPIOPath(rawPath)
	if name == "" {
		return errors.New("empty cpio file path")
	}
	if size < 0 {
		return fmt.Errorf("negative cpio file size for %s", name)
	}
	if size > math.MaxUint32 {
		return fmt.Errorf("cpio file %s exceeds 4 GiB limit", name)
	}
	if err := c.ensureParents(name); err != nil {
		return err
	}
	if err := c.writeHeader(name, cpioModeReg|(perm&0o7777), 0, 0, 1, uint32(size)); err != nil {
		return err
	}
	if size > 0 {
		copied, err := io.CopyN(c.w, r, size)
		if err != nil {
			return fmt.Errorf("copying %s into initramfs: %w", name, err)
		}
		if copied != size {
			return io.ErrUnexpectedEOF
		}
		if err := c.pad4(int(size % 4)); err != nil {
			return err
		}
	}
	return nil
}

func (c *cpioWriter) WriteSymlink(rawPath, target string) error {
	name := normalizeCPIOPath(rawPath)
	if name == "" {
		return errors.New("empty cpio symlink path")
	}
	if err := c.ensureParents(name); err != nil {
		return err
	}
	targetBytes := []byte(target)
	if uint64(len(targetBytes)) > math.MaxUint32 {
		return fmt.Errorf("cpio symlink target for %s is too long", name)
	}
	if err := c.writeHeader(name, cpioModeLnk|0o777, 0, 0, 1, uint32(len(targetBytes))); err != nil {
		return err
	}
	if len(targetBytes) > 0 {
		if _, err := c.w.Write(targetBytes); err != nil {
			return err
		}
		if err := c.pad4(len(targetBytes)); err != nil {
			return err
		}
	}
	return nil
}

func (c *cpioWriter) Close() error {
	return c.writeHeader("TRAILER!!!", 0, 0, 0, 1, 0)
}

// copyTarGzIntoCPIO streams entries from a `.tar.gz` archive into `cpioOut`.
// If `filter` is non-nil, it maps an archive entry path to `(destPath, keep)`.
func copyTarGzIntoCPIO(
	r io.Reader,
	cpioOut *cpioWriter,
	filter func(entryPath string) (destPath string, keep bool),
) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		entryPath := normalizeCPIOPath(hdr.Name)
		if entryPath == "" {
			continue
		}
		destPath := entryPath
		if filter != nil {
			var keep bool
			destPath, keep = filter(entryPath)
			if !keep {
				continue
			}
			destPath = normalizeCPIOPath(destPath)
			if destPath == "" {
				continue
			}
		}
		perm := uint32(hdr.Mode) & 0o7777
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := cpioOut.WriteDir(destPath, perm); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := cpioOut.WriteFileFromReader(destPath, perm, hdr.Size, tr); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := cpioOut.WriteSymlink(destPath, hdr.Linkname); err != nil {
				return err
			}
		case tar.TypeLink:
			// Convert tar hardlinks (e.g. BusyBox applets) to absolute symlinks.
			normalizedTarget := normalizeCPIOPath(hdr.Linkname)
			if normalizedTarget == "" {
				continue
			}
			linkTarget := "/" + normalizedTarget
			if err := cpioOut.WriteSymlink(destPath, linkTarget); err != nil {
				return err
			}
		}
	}
}
