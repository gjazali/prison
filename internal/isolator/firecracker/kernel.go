package firecracker

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"strings"

	"prison/internal/isolator/vmdriver"
)

const kernelVersionFile = "version"

func kernelArchiveName() string {
	return "linux-" + runtime.GOARCH + ".gz"
}

// kernelPath unpacks the embedded kernel once for each version and content.
func (driver *Driver) kernelPath() (string, error) {
	if err := driver.vm.RequireStateDirectory(); err != nil {
		return "", err
	}
	target, found, err := vmdriver.UnpackEmbeddedKernel(
		driver.kernel,
		kernelArchiveName(),
		func(digest string) (string, error) {
			version, err := driver.readKernelFile(kernelVersionFile)
			if err != nil {
				return "", fmt.Errorf("cannot read the kernel version: %w", err)
			}
			return filepath.Join(
				driver.vm.StateDirectory(), "kernel",
				strings.TrimSpace(string(version))+"-"+digest[:12],
				"linux",
			), nil
		},
		0o755, 0o644,
	)
	if err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("this build has no guest kernel. " +
			"Run `make kernel`, then build prison again")
	}
	return target, nil
}

func (driver *Driver) readKernelFile(name string) ([]byte, error) {
	if driver.kernel == nil {
		return nil, fs.ErrNotExist
	}
	return fs.ReadFile(driver.kernel, name)
}
