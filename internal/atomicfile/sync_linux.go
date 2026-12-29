//go:build linux

package atomicfile

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// syncWithoutBarrier uses `file.Sync` on Linux so filesystems with
// inode-scoped recovery (such as btrfs, F2FS, NFS, and FUSE) record every
// written file durably. Parallel workers amortize journal commits.
func syncWithoutBarrier(file *os.File) error {
	return file.Sync()
}

func syncDirectory(directory string) error {
	handle, err := os.Open(directory)
	if err != nil {
		return fmt.Errorf("cannot open %s: %w", directory, err)
	}
	syncErr := handle.Sync()
	closeErr := handle.Close()
	if syncErr != nil && !isUnsupportedDirSync(syncErr) {
		return fmt.Errorf("cannot sync %s: %w", directory, syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("cannot close %s: %w", directory, closeErr)
	}
	return nil
}

func isUnsupportedDirSync(err error) bool {
	return errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.EROFS)
}

func commitBatch(rootDirectory string, directories []string) error {
	if len(directories) == 0 {
		if rootDirectory == "" {
			return nil
		}
		return syncDirectory(rootDirectory)
	}
	seen := make(map[string]bool, len(directories))
	for _, directory := range directories {
		if directory == "" || seen[directory] {
			continue
		}
		seen[directory] = true
		if err := syncDirectory(directory); err != nil {
			return err
		}
	}
	return nil
}
