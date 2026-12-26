package vz

import (
	"context"
	"fmt"

	"prison/internal/isolator"
	"prison/internal/isolator/vmdriver"
)

func validateNetworkName(name string) error {
	if !vmdriver.NetworkNamePattern.MatchString(name) || len(name) > 63 {
		return fmt.Errorf("network name %q is not valid. Use lowercase letters, digits, and dashes",
			name)
	}
	return nil
}

// Network reports a host-only logical network backed by pure virtio-vsock.
// Gateway and SubnetV4 are empty because boxes have no host IP interface.
func (driver *Driver) Network(ctx context.Context, name string) (isolator.NetworkInfo, error) {
	if err := validateNetworkName(name); err != nil {
		return isolator.NetworkInfo{}, err
	}
	return isolator.NetworkInfo{
		Name:                 name,
		Exists:               true,
		HostOnly:             true,
		RequiresHostFirewall: false,
	}, nil
}

func (driver *Driver) EnsureNetwork(ctx context.Context, name string) error {
	return validateNetworkName(name)
}
