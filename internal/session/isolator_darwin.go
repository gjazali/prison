package session

import (
	"io/fs"

	"prison"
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
) (isolator.Isolator, error) {
	brokerPort := 0
	if overrides != nil {
		brokerPort = overrides.BrokerPort
	}
	kernel, _ := fs.Sub(prison.KernelAssets, prison.KernelDir)
	return vz.New(vz.Options{
		StateDirectory:    root.IsolatorDir(),
		BrokerProxySocket: root.BrokerProxySocket(),
		BrokerPort:        brokerPort,
		Executable:        executable,
		Version:           version,
		Kernel:            kernel,
		GuestAssets:       assets,
	}), nil
}
