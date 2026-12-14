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
	fmt.Fprintf(w, "  %-12s %s\n", "kernel", driver.describeAsset(driver.kernelAssetSpec()))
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
// apparent file sizes so sparse `.ext4` disk images report real disk usage.
func allocatedBytes(root string) int64 {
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

func (driver *Driver) describeAsset(spec assetSpec) string {
	if override := strings.TrimSpace(driver.getenv(spec.envVar)); override != "" {
		if driver.fileExists(override) {
			return fmt.Sprintf("%s (%s)", override, spec.envVar)
		}
		return fmt.Sprintf("missing (%s=%s)", spec.envVar, override)
	}
	if spec.pinnedSHA256 != "" {
		cached := driver.cachedAssetPath(spec, spec.pinnedSHA256)
		if driver.fileExists(cached) {
			return cached
		}
	}
	entries, err := os.ReadDir(driver.assetsDirectory())
	if err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			candidate := filepath.Join(driver.assetsDirectory(), entry.Name(), spec.unpackedName)
			if driver.fileExists(candidate) {
				return candidate
			}
		}
	}
	return "not cached yet (downloaded on first `prison up` or `prison build`)"
}

func (driver *Driver) describeBuilderState() string {
	rootfsDesc := driver.describeAsset(driver.builderAssetSpec())
	if driver.stateDirectory == "" {
		return rootfsDesc
	}
	builderDir := driver.builderDirectory()
	running := driver.processForDirectory(builderDir) != 0
	cachePath := filepath.Join(builderDir, builderCacheDisk)
	hasCache := driver.fileExists(cachePath)
	switch {
	case running:
		return fmt.Sprintf("running (%s)", rootfsDesc)
	case hasCache:
		return fmt.Sprintf("stopped, cache present (%s)", rootfsDesc)
	default:
		return fmt.Sprintf("idle (%s)", rootfsDesc)
	}
}
