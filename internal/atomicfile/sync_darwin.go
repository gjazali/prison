//go:build darwin

package atomicfile

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// syncWithoutBarrier calls plain `fsync` so the kernel flushes dirty data and
// metadata without triggering a per-file `F_FULLFSYNC` drive cache flush.
func syncWithoutBarrier(file *os.File) error {
	raw, err := file.SyscallConn()
	if err != nil {
		return file.Sync()
	}
	var syncErr error
	controlErr := raw.Control(func(fd uintptr) {
		for {
			syncErr = unix.Fsync(int(fd))
			if syncErr != unix.EINTR {
				return
			}
		}
	})
	if controlErr != nil {
		return controlErr
	}
	return syncErr
}

func syncDirectory(directory string) error {
	handle, err := os.Open(directory)
	if err != nil {
		return fmt.Errorf("cannot open %s: %w", directory, err)
	}
	syncErr := handle.Sync()
	closeErr := handle.Close()
	if syncErr != nil {
		return fmt.Errorf("cannot sync %s: %w", directory, syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("cannot close %s: %w", directory, closeErr)
	}
	return nil
}

// commitBatch issues one `F_FULLFSYNC` on `rootDirectory`, committing the APFS
// volume checkpoint and drive write cache for prior `fsync`ed writes.
func commitBatch(rootDirectory string, _ []string) error {
	if rootDirectory == "" {
		return nil
	}
	return syncDirectory(rootDirectory)
}
