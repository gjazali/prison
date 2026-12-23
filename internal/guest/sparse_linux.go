//go:build linux

package guest

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// copySparseFile copies `srcPath` to `dstPath` using `SEEK_DATA` / `SEEK_HOLE`
// so unallocated ext4 blocks stay sparse holes on the host filesystem.
func copySparseFile(srcPath, dstPath string, totalSize int64) (retErr error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = dst.Close()
		}
		if retErr != nil {
			_ = os.Remove(dstPath)
		}
	}()
	if err := dst.Truncate(totalSize); err != nil {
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
				return seekErr
			}
			if _, seekErr := dst.Seek(0, io.SeekStart); seekErr != nil {
				return seekErr
			}
			if _, copyErr := io.CopyBuffer(dst, src, buf); copyErr != nil {
				return copyErr
			}
			closed = true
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
					return writeErr
				}
				pos += int64(n)
				remaining -= int64(n)
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					break
				}
				return readErr
			}
		}
		offset = holeStart
	}
	closed = true
	return dst.Close()
}
