package egress

import "testing"

func TestGatewayParsing(t *testing.T) {
	address, ok := parseIPRouteDefault(
		"default via 192.168.128.1 dev eth0 proto dhcp src 192.168.128.2\n")
	if !ok || address.String() != "192.168.128.1" {
		t.Fatalf("parseIPRouteDefault() = %v, %v, want 192.168.128.1", address, ok)
	}
	if _, ok := parseIPRouteDefault("192.168.128.0/24 dev eth0\n"); ok {
		t.Fatal("parseIPRouteDefault(no default) = found, want not found")
	}
	procRoute := "Iface\tDestination\tGateway\tFlags\n" +
		"eth0\t0080A8C0\t00000000\t0001\n" +
		"eth0\t00000000\t0180A8C0\t0003\n"
	address, err := parseProcNetRoute(procRoute)
	if err != nil || address.String() != "192.168.128.1" {
		t.Fatalf("parseProcNetRoute() = %v, %v, want 192.168.128.1", address, err)
	}
}
