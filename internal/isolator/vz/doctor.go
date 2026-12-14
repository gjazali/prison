package vz

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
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

	if images, err := driver.ListImages(ctx); err == nil {
		fmt.Fprintf(w, "  %-12s %d stored\n", "images", len(images))
	}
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
