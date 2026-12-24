//go:build !darwin && !linux

package session

import (
	"fmt"
	"io/fs"
	"runtime"

	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/state"
)

const IsolatorName = ""

func newIsolator(
	_ *state.Root, _ *config.Overrides, _ fs.FS, _, _ string,
	_ func(format string, arguments ...any),
) (isolator.Isolator, error) {
	return nil, fmt.Errorf("prison does not run on %s", runtime.GOOS)
}
