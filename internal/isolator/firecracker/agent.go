package firecracker

import (
	"context"

	"prison/internal/isolator/machineclient"
)

func askAgent(ctx context.Context, socket, operation string) error {
	return machineclient.Ask(ctx, socket, operation)
}
