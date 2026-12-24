package session

import (
	"fmt"
	"io/fs"

	"prison"
	"prison/internal/broker/protocol"
	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/isolator/vz"
	"prison/internal/state"
)

const IsolatorName = "apple-vz"

func newIsolator(
	root *state.Root,
	overrides *config.Overrides,
	assets fs.FS,
	executable, version string,
	progress func(format string, arguments ...any),
) (isolator.Isolator, error) {
	brokerPort := protocol.DefaultBrokerPort
	if overrides != nil && overrides.BrokerPort > 0 {
		brokerPort = overrides.BrokerPort
	}
	kernel, err := fs.Sub(prison.KernelAssets, prison.KernelDir)
	if err != nil {
		return nil, fmt.Errorf("the kernel is missing from this build: %w", err)
	}
	return vz.New(vz.Options{
		StateDirectory:     root.IsolatorDir(),
		BrokerProxySocket:  root.BrokerProxySocket(),
		BrokerPort:         brokerPort,
		Executable:         executable,
		Version:            version,
		ReleaseTag:         vz.ReleaseTag,
		PinnedKernelSHA256: vz.PinnedKernelSHA256,
		Kernel:             kernel,
		GuestAssets:        assets,
		Progress:           progress,
	}), nil
}
