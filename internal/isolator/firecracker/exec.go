package firecracker

import (
	"context"
	"fmt"
	"path/filepath"

	"prison/internal/isolator"
	"prison/internal/isolator/machineclient"
)

func (driver *Driver) Exec(
	ctx context.Context, spec isolator.ExecSpec,
) (int, error) {
	if driver.processOf(spec.Box) == 0 {
		return 0, fmt.Errorf("box %s is not running", spec.Box)
	}
	socket := filepath.Join(driver.boxDirectory(spec.Box), vsockSocketFile)
	return machineclient.Exec(ctx, socket, spec)
}
