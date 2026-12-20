// Package disksize measures allocated filesystem blocks and formats byte
// counts.
package disksize

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"syscall"
)

// AllocatedBytes sums physical 512-byte blocks (`Stat_t.Blocks`) with hardlink
// deduplication so sparse disks and shared blobs report real disk usage.
func AllocatedBytes(root string) int64 {
	type inodeKey struct {
		dev uint64
		ino uint64
	}
	seen := map[inodeKey]bool{}
	var total int64
	_ = filepath.WalkDir(
		root,
		func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return nil
			}
			info, statErr := entry.Info()
			if statErr != nil {
				return nil
			}
			if stat, ok := info.Sys().(*syscall.Stat_t); ok {
				key := inodeKey{
					dev: uint64(stat.Dev),
					ino: uint64(stat.Ino),
				}
				if seen[key] {
					return nil
				}
				seen[key] = true
				total += stat.Blocks * 512
				return nil
			}
			total += info.Size()
			return nil
		},
	)
	return total
}

func FormatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%dB", bytes)
	}
	units := []string{"K", "M", "G", "T", "P"}
	value := float64(bytes)
	index := -1
	for value >= unit && index < len(units)-1 {
		value /= unit
		index++
	}
	return fmt.Sprintf("%.1f%s", value, units[index])
}
