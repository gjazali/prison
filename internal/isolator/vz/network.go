package vz

import (
	"context"
	"fmt"
	"regexp"

	"prison/internal/isolator"
)

var networkNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

func validateNetworkName(name string) error {
	if !networkNamePattern.MatchString(name) || len(name) > 63 {
		return fmt.Errorf("network name %q is not valid. Use lowercase letters, digits, and dashes",
			name)
	}
	return nil
}

// Network reports a host-only logical network backed by pure virtio-vsock.
// Gateway and SubnetV4 are intentionally empty because boxes have no host IP
// interface.
func (driver *Driver) Network(ctx context.Context, name string) (isolator.NetworkInfo, error) {
	if err := validateNetworkName(name); err != nil {
		return isolator.NetworkInfo{}, err
	}
	return isolator.NetworkInfo{
		Name:     name,
		Exists:   true,
		HostOnly: true,
	}, nil
}

func (driver *Driver) EnsureNetwork(ctx context.Context, name string) error {
	return validateNetworkName(name)
}
