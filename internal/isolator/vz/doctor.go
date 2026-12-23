package vz

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"prison/internal/disksize"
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
	imagesBytes := disksize.AllocatedBytes(driver.imagesDirectory())
	boxesBytes := disksize.AllocatedBytes(driver.boxesDirectory())
	builderBytes := disksize.AllocatedBytes(driver.builderDirectory())
	assetsBytes := disksize.AllocatedBytes(driver.assetsDirectory())

	fmt.Fprintf(w, "\n  disk usage\n")
	fmt.Fprintf(w, "    %-10s %s (%d stored)\n", "images", disksize.FormatBytes(imagesBytes), imageCount)
	fmt.Fprintf(w, "    %-10s %s (%d present)\n", "boxes", disksize.FormatBytes(boxesBytes), boxCount)
	fmt.Fprintf(w, "    %-10s %s\n", "builder", disksize.FormatBytes(builderBytes))
	fmt.Fprintf(w, "    %-10s %s\n", "assets", disksize.FormatBytes(assetsBytes))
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
	if driver.pinnedKernelSHA256 != "" {
		cached := driver.cachedKernelPath(driver.pinnedKernelSHA256)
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
