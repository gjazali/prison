package vz

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func (driver *Driver) Doctor(ctx context.Context, w io.Writer) {
	helper, err := driver.helperPath()
	if err != nil {
		fmt.Fprintf(w, "  %-12s %s\n", "prison-vz", err.Error())
	} else {
		stdout, stderr, status, runErr := driver.run(ctx, hostCommand{
			name:      helper,
			arguments: []string{"check"},
		})
		state := strings.TrimSpace(stdout)
		if runErr != nil {
			state = fmt.Sprintf("error: %v", runErr)
		} else if status != 0 {
			state = strings.TrimSpace(stderr)
		}
		fmt.Fprintf(w, "  %-12s %s (%s)\n", "prison-vz", helper, state)
	}

	fmt.Fprintf(w, "  %-12s %s\n", "transport", "virtio-vsock + virtiofs (no vmnet / no pf)")
	fmt.Fprintf(w, "  %-12s %s\n", "kernel", driver.describeKernelState())
	fmt.Fprintf(w, "  %-12s %s\n", "builder", driver.describeBuilderState())
	driver.reportDiskUsage(ctx, w)
}

func (driver *Driver) reportDiskUsage(ctx context.Context, w io.Writer) {
	if driver.stateDirectory == "" {
		return
	}
	imageCount := 0
	if images, err := driver.ListImages(ctx); err == nil {
		imageCount = len(images)
	}
	boxCount := 0
	if boxes, err := driver.ListBoxes(ctx); err == nil {
		boxCount = len(boxes)
	}
	imagesBytes := allocatedBytes(driver.imagesDirectory())
	boxesBytes := allocatedBytes(driver.boxesDirectory())
	builderBytes := allocatedBytes(driver.builderDirectory())
	assetsBytes := allocatedBytes(driver.assetsDirectory())

	fmt.Fprintf(w, "\n  disk usage\n")
	fmt.Fprintf(w, "    %-10s %s (%d stored)\n", "images", formatBytes(imagesBytes), imageCount)
	fmt.Fprintf(w, "    %-10s %s (%d present)\n", "boxes", formatBytes(boxesBytes), boxCount)
	fmt.Fprintf(w, "    %-10s %s\n", "builder", formatBytes(builderBytes))
	fmt.Fprintf(w, "    %-10s %s\n", "assets", formatBytes(assetsBytes))
}

// allocatedBytes sums physical 512-byte blocks (`Stat_t.Blocks`) rather than
// apparent file sizes, deduplicating hardlinked inodes so sparse `.ext4` disks
// and composed OCI layouts with hardlinked layer blobs report real disk usage.
func allocatedBytes(root string) int64 {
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

func formatBytes(bytes int64) string {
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

func (driver *Driver) describeKernelState() string {
	if override := strings.TrimSpace(driver.getenv(kernelAssetEnv)); override != "" {
		if driver.fileExists(override) {
			return fmt.Sprintf("%s (%s)", override, kernelAssetEnv)
		}
		return fmt.Sprintf("missing (%s=%s)", kernelAssetEnv, override)
	}
	if driver.kernelFS != nil {
		if data, err := fs.ReadFile(driver.kernelFS, kernelArchiveAsset); err == nil && len(data) > 0 {
			if ver, vErr := fs.ReadFile(driver.kernelFS, "version"); vErr == nil {
				return fmt.Sprintf("embedded (%s)", strings.TrimSpace(string(ver)))
			}
			return "embedded"
		}
	}
	if PinnedKernelSHA256 != "" {
		cached := driver.cachedKernelPath(PinnedKernelSHA256)
		if driver.fileExists(cached) {
			return cached
		}
	}
	entries, err := os.ReadDir(driver.assetsDirectory())
	if err == nil {
		for _, entry := range entries {
			if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "kernel-") {
				continue
			}
			candidate := filepath.Join(driver.assetsDirectory(), entry.Name(), "Image")
			if driver.fileExists(candidate) {
				return candidate
			}
		}
	}
	return "not cached yet (run `make kernel && make` or downloaded on first `prison up`)"
}

func (driver *Driver) describeBuilderState() string {
	initrdDesc := "auto-initramfs (Alpine " + alpineVersion + " + BuildKit " + buildkitVersion + ")"
	if override := strings.TrimSpace(driver.getenv(builderInitrdEnv)); override != "" {
		initrdDesc = fmt.Sprintf("%s (%s)", override, builderInitrdEnv)
	}
	if driver.stateDirectory == "" {
		return initrdDesc
	}
	builderDir := driver.builderDirectory()
	running := driver.processForDirectory(builderDir) != 0
	cachePath := filepath.Join(builderDir, builderCacheDisk)
	hasCache := driver.fileExists(cachePath)
	switch {
	case running:
		return fmt.Sprintf("running (%s)", initrdDesc)
	case hasCache:
		return fmt.Sprintf("stopped, cache present (%s)", initrdDesc)
	default:
		return fmt.Sprintf("idle (%s)", initrdDesc)
	}
}
