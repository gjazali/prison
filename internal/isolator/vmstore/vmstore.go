// Package vmstore provides shared record, memory parsing, log, and archive
// helpers for microVM isolators.
package vmstore

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"prison/internal/atomicfile"
	"prison/internal/isolator"
	"prison/internal/machine"
)

// BoxDisk links a host disk image to its guest block device and mount point.
type BoxDisk struct {
	Source   string `json:"source"`
	Device   string `json:"device"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// BuildBoxDisks assigns Linux virtio block device paths from `/dev/vdc` to
// `/dev/vdz` for extra disk mounts.
func BuildBoxDisks(mounts []isolator.DiskMount) ([]BoxDisk, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	seenSources := make(map[string]bool, len(mounts))
	seenTargets := make(map[string]bool, len(mounts))
	disks := make([]BoxDisk, 0, len(mounts))
	for index, mount := range mounts {
		if !filepath.IsAbs(mount.Source) {
			return nil, fmt.Errorf(
				"disk mount source %q must be an absolute path", mount.Source)
		}
		if !filepath.IsAbs(mount.Target) {
			return nil, fmt.Errorf(
				"disk mount target %q must be an absolute path", mount.Target)
		}
		source := filepath.Clean(mount.Source)
		target := filepath.Clean(mount.Target)
		if target == "/" {
			return nil, fmt.Errorf("disk mount target must not be /")
		}
		if seenSources[source] {
			return nil, fmt.Errorf("disk source %s is attached more than once",
				source)
		}
		if seenTargets[target] {
			return nil, fmt.Errorf("disk target %s is mounted more than once",
				target)
		}
		device, err := machine.ExtraDiskDevice(index)
		if err != nil {
			return nil, err
		}
		seenSources[source] = true
		seenTargets[target] = true
		disks = append(disks, BoxDisk{
			Source:   source,
			Device:   device,
			Target:   target,
			ReadOnly: mount.ReadOnly,
		})
	}
	return disks, nil
}

func MachineDisks(disks []BoxDisk) []machine.Disk {
	if len(disks) == 0 {
		return nil
	}
	result := make([]machine.Disk, 0, len(disks))
	for _, disk := range disks {
		result = append(result, machine.Disk{
			Device:   disk.Device,
			Target:   disk.Target,
			ReadOnly: disk.ReadOnly,
		})
	}
	return result
}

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
	return atomicfile.WriteFunc(target, fileMode, func(file *os.File) error {
		_, err := io.Copy(file, gz)
		return err
	})
}
