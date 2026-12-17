package broker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"

	"prison/internal/broker/relay"
	"prison/internal/policy"
)

var errRestrictedAddress = fmt.Errorf("destination resolves to a restricted host address: %w",
	relay.ErrForbidden)

func isRestrictedAddressError(err error) bool {
	return errors.Is(err, errRestrictedAddress)
}

func (broker *Broker) checkLiteralAddress(host string) error {
	if broker.options.AllowLoopbackEgress {
		return nil
	}
	addr, ok := policy.ParseHostAddr(host)
	if !ok {
		return nil
	}
	if policy.IsRestrictedHostAddr(addr) {
		return fmt.Errorf("%s: %w", addr, errRestrictedAddress)
	}
	return nil
}

func (broker *Broker) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid port %q", portText)
	}
	return broker.dialUpstream(ctx, network, host, port)
}

func (broker *Broker) dialUpstream(ctx context.Context, network, host string, port int) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, connectDialTimeout)
	defer cancel()
	dialer := net.Dialer{
		Timeout:   connectDialTimeout,
		KeepAlive: 30 * time.Second,
	}
	portText := strconv.Itoa(port)
	if addr, ok := policy.ParseHostAddr(host); ok {
		if !broker.options.AllowLoopbackEgress && policy.IsRestrictedHostAddr(addr) {
			return nil, fmt.Errorf("%s: %w", addr, errRestrictedAddress)
		}
		return dialer.DialContext(dialCtx, network, net.JoinHostPort(addr.String(), portText))
	}

	addrs, err := net.DefaultResolver.LookupNetIP(dialCtx, lookupNetworkFor(network), host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("no IP addresses found for %s", host)
	}
	if !broker.options.AllowLoopbackEgress {
		for _, addr := range addrs {
			if policy.IsRestrictedHostAddr(addr) {
				return nil, fmt.Errorf("%s (%s): %w", host, addr.Unmap(), errRestrictedAddress)
			}
		}
	}
	return dialResolvedAddresses(dialCtx, &dialer, network, addrs, portText)
}

func lookupNetworkFor(network string) string {
	switch network {
	case "tcp4", "udp4":
		return "ip4"
	case "tcp6", "udp6":
		return "ip6"
	default:
		return "ip"
	}
}

func dialResolvedAddresses(ctx context.Context, dialer *net.Dialer, network string,
	addrs []netip.Addr, portText string) (net.Conn, error) {
	var lastErr error
	for _, addr := range addrs {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), portText))
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}
