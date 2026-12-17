// Package vmstore holds shared storage, memory parsing, logging, and disk
// accounting helpers used by microVM isolators.
package vmstore

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"prison/internal/state"
)

// ParseMemoryMiB converts a memory size such as "512M", "8G", or "2gb" into
// MiB, returning defaultMiB when size is empty.
func ParseMemoryMiB(size string, defaultMiB int) (int, error) {
	if size == "" {
		return defaultMiB, nil
	}
	units := map[byte]int{'M': 1, 'G': 1024, 'T': 1024 * 1024}
	trimmed := strings.TrimSuffix(strings.ToUpper(size), "B")
	if len(trimmed) < 2 {
		return 0, fmt.Errorf("memory size %q is not valid", size)
	}
	multiplier, found := units[trimmed[len(trimmed)-1]]
	number, err := strconv.Atoi(trimmed[:len(trimmed)-1])
	if !found || err != nil || number <= 0 {
		return 0, fmt.Errorf("memory size %q is not valid", size)
	}
	return number * multiplier, nil
}

// ReadRecord loads a JSON box record from `<boxDir>/<recordFile>`.
func ReadRecord[T any](boxDir, recordFile, name string) (T, bool, error) {
	var record T
	content, err := os.ReadFile(filepath.Join(boxDir, recordFile))
	if errors.Is(err, os.ErrNotExist) {
		return record, false, nil
	}
	if err != nil {
		return record, false, fmt.Errorf("cannot read box %s: %w", name, err)
	}
	if err := json.Unmarshal(content, &record); err != nil {
		return record, false, fmt.Errorf("the record of box %s is not valid: %w", name, err)
	}
	return record, true, nil
}

// ListRecords loads every box record stored directly under boxesDir.
func ListRecords[T any](boxesDir, recordFile string) ([]T, error) {
	entries, err := os.ReadDir(boxesDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot list boxes: %w", err)
	}
	var records []T
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		record, found, err := ReadRecord[T](
			filepath.Join(boxesDir, entry.Name()), recordFile, entry.Name())
		if err != nil {
			return nil, err
		}
		if found {
			records = append(records, record)
		}
	}
	return records, nil
}

// CopyLogs streams logPath to w with a box-specific open error.
func CopyLogs(logPath, boxName string, w io.Writer) error {
	file, err := os.Open(logPath)
	if err != nil {
		return fmt.Errorf("cannot read the logs of box %s: %w", boxName, err)
	}
	defer file.Close()
	_, err = io.Copy(w, file)
	return err
}

// ReadLogTail returns the last maxLines lines of logPath formatted for
// appending to startup errors, or "" when the log is missing or empty.
func ReadLogTail(logPath string, maxLines int) string {
	content, err := os.ReadFile(logPath)
	if err != nil || len(content) == 0 {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(content), "\n"), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	if len(lines) == 1 && lines[0] == "" {
		return ""
	}
	return ":\n  " + strings.Join(lines, "\n  ")
}

// AllocatedBytes sums physical 512-byte blocks (`Stat_t.Blocks`) rather than
// apparent file sizes, deduplicating hardlinked inodes so sparse `.ext4` disks
// and composed OCI layouts with hardlinked layer blobs report real disk usage.
func AllocatedBytes(root string) int64 {
	type inodeKey struct {
		dev uint64
		ino uint64
	}
	seen := map[inodeKey]bool{}
	var total int64
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		info, statErr := entry.Info()
		if statErr != nil {
			return nil
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			key := inodeKey{dev: uint64(stat.Dev), ino: uint64(stat.Ino)}
			if seen[key] {
				return nil
			}
			seen[key] = true
			total += stat.Blocks * 512
			return nil
		}
		total += info.Size()
		return nil
	})
	return total
}

// FormatBytes formats a byte count as a compact binary-prefixed size string.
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

// UnpackGzip decompresses r into target atomically, creating parent
// directories with dirMode.
func UnpackGzip(r io.Reader, target string, dirMode, fileMode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(target), dirMode); err != nil {
		return err
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	return state.WriteFileAtomicFunc(target, fileMode, func(file *os.File) error {
		_, err := io.Copy(file, gz)
		return err
	})
}
