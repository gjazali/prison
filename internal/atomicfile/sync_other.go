//go:build !darwin && !linux

package atomicfile

import (
	"fmt"
	"os"
)

func syncWithoutBarrier(file *os.File) error {
	return file.Sync()
}

func syncDirectory(directory string) error {
	handle, err := os.Open(directory)
	if err != nil {
		return fmt.Errorf("cannot open %s: %w", directory, err)
	}
	_ = handle.Sync()
	if err := handle.Close(); err != nil {
		return fmt.Errorf("cannot close %s: %w", directory, err)
	}
	return nil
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
