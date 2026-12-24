package session

import (
	"fmt"
	"io/fs"

	"prison"
	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/isolator/firecracker"
	"prison/internal/state"
)

const IsolatorName = "aws-firecracker"

func newIsolator(
	root *state.Root, _ *config.Overrides, _ fs.FS, _, _ string,
	progress func(format string, arguments ...any),
) (isolator.Isolator, error) {
	kernel, err := fs.Sub(prison.KernelAssets, prison.KernelDir)
	if err != nil {
		return nil, fmt.Errorf("the kernel is missing from this build: %w", err)
	}
	return firecracker.New(firecracker.Options{
		StateDirectory: root.IsolatorDir(),
		Kernel:         kernel,
		Progress:       progress,
	}), nil
}
