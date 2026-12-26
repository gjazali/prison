//go:build linux

package egress

import (
	"net/netip"
	"os"

	"prison/internal/guest/procrun"
)

func defaultGateway(runner *procrun.Runner) (netip.Addr, error) {
	if output, err := runner.Run("ip", "route", "show", "default"); err == nil {
		if address, ok := parseIPRouteDefault(output); ok {
			return address, nil
		}
	}
	content, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return netip.Addr{}, err
	}
	return parseProcNetRoute(string(content))
}
