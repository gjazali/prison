package vz

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"prison/internal/disksize"
	"prison/internal/isolator"
	"prison/internal/isolator/vmdriver"
)

func (driver *Driver) Doctor(ctx context.Context) []isolator.DoctorSection {
	var helperValue string
	helper, err := driver.helperPath()
	if err != nil {
		helperValue = err.Error()
	} else if verErr := driver.checkHelperVersion(ctx, helper); verErr != nil {
		helperValue = verErr.Error()
	} else {
		stdout, stderr, status, runErr := vmdriver.CaptureCommand(ctx, driver.run, helper, "check")
		state := strings.TrimSpace(stdout)
		if runErr != nil {
			state = fmt.Sprintf("error: %v", runErr)
		} else if status != 0 {
			state = strings.TrimSpace(stderr)
		}
		helperValue = fmt.Sprintf("%s (%s)", helper, state)
	}

	sections := []isolator.DoctorSection{{
		Entries: []isolator.DoctorEntry{
			{Label: "prison-vz", Value: helperValue},
			{Label: "transport", Value: "virtio-vsock + virtiofs (no vmnet / no pf)"},
			{Label: "kernel", Value: driver.describeKernelState()},
			{Label: "builder", Value: driver.describeBuilderState()},
		},
	}}
	if diskSection, ok := driver.diskUsageSection(ctx); ok {
		sections = append(sections, diskSection)
	}
	return sections
}

func (driver *Driver) diskUsageSection(ctx context.Context) (isolator.DoctorSection, bool) {
	if driver.vm.StateDirectory() == "" {
		return isolator.DoctorSection{}, false
	}
	imageCount := 0
	if images, err := driver.ListImages(ctx); err == nil {
		imageCount = len(images)
	}
	boxCount := 0
	if boxes, err := driver.ListBoxes(ctx); err == nil {
		boxCount = len(boxes)
	}
	imagesBytes := disksize.AllocatedBytes(driver.vm.ImagesDirectory())
	boxesBytes := disksize.AllocatedBytes(driver.vm.BoxesDirectory())
	builderBytes := disksize.AllocatedBytes(driver.builderDirectory())
	assetsBytes := disksize.AllocatedBytes(driver.assetsDirectory())

	return isolator.DoctorSection{
		Title: "disk usage",
		Entries: []isolator.DoctorEntry{
			{
				Label: "images",
				Value: fmt.Sprintf("%s (%d stored)", disksize.FormatBytes(imagesBytes), imageCount),
			},
			{
				Label: "boxes",
				Value: fmt.Sprintf("%s (%d present)", disksize.FormatBytes(boxesBytes), boxCount),
			},
			{
				Label: "builder",
				Value: disksize.FormatBytes(builderBytes),
			},
			{
				Label: "assets",
				Value: disksize.FormatBytes(assetsBytes),
			},
		},
	}, true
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
	if driver.vm.StateDirectory() == "" {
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
