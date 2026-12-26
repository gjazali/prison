package session

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"prison/internal/policy"
)

const (
	ingestDialTimeout           = 15 * time.Second
	ingestTLSHandshakeTimeout   = 15 * time.Second
	ingestResponseHeaderTimeout = 30 * time.Second
	ingestMaxRedirects          = 10
)

var errRestrictedIngestHost = errors.New(
	"destination resolves to a restricted host address")

// netIPResolver matches the subset of `*net.Resolver` used by the SSRF-safe
// dialer so tests can inject deterministic DNS lookups.
type netIPResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

type ingestHTTPConfig struct {
	AllowLoopback bool
	Resolver      netIPResolver
	TLSConfig     *tls.Config
	transport     http.RoundTripper
}

func validateSourceURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("source URL %q is not valid: %w", raw, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf(
			"unsupported URL scheme %q. Use http:// or https://", parsed.Scheme)
	}
	if parsed.Hostname() == "" {
		return nil, fmt.Errorf("source URL %q has no host", raw)
	}
	if strings.Contains(parsed.Hostname(), "%") {
		return nil, fmt.Errorf(
			"source URL %q must not contain an IPv6 zone", raw)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("source URL must not contain credentials")
	}
	if portText := parsed.Port(); portText != "" {
		if _, ok := policy.ParsePort(portText); !ok {
			return nil, fmt.Errorf(
				"source URL %q has an invalid port %q", raw, portText)
		}
	}
	return parsed, nil
}

func isBlockedHostAddr(addr netip.Addr, allowLoopback bool) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if allowLoopback && addr.IsLoopback() {
		return false
	}
	return policy.IsRestrictedHostAddr(addr)
}

func checkResolvedAddresses(
	host string, addrs []netip.Addr, allowLoopback bool,
) error {
	if len(addrs) == 0 {
		return fmt.Errorf("no IP addresses found for %s", host)
	}
	for _, addr := range addrs {
		if isBlockedHostAddr(addr, allowLoopback) {
			return fmt.Errorf("%s (%s): %w",
				host, addr.Unmap(), errRestrictedIngestHost)
		}
	}
	return nil
}

func checkURLHostAddresses(ctx context.Context, parsed *url.URL,
	cfg ingestHTTPConfig) error {
	host := parsed.Hostname()
	if addr, ok := policy.ParseHostAddr(host); ok {
		if isBlockedHostAddr(addr, cfg.AllowLoopback) {
			return fmt.Errorf("%s: %w", addr, errRestrictedIngestHost)
		}
		return nil
	}
	resolver := cfg.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	lookupCtx, cancel := context.WithTimeout(ctx, ingestDialTimeout)
	defer cancel()
	addrs, err := resolver.LookupNetIP(lookupCtx, "ip", host)
	if err != nil {
		return fmt.Errorf("cannot resolve %s: %w", host, err)
	}
	return checkResolvedAddresses(host, addrs, cfg.AllowLoopback)
}

func newSafeHTTPClient(cfg ingestHTTPConfig,
	onVisit func(*url.URL)) (*http.Client, error) {
	transport := cfg.transport
	if transport == nil {
		tlsConfig := cfg.TLSConfig
		if tlsConfig == nil {
			var err error
			tlsConfig, err = TLSConfigFromEnv()
			if err != nil {
				return nil, err
			}
		}
		resolver := cfg.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		transport = &http.Transport{
			// `Proxy` stays nil so environment proxy variables cannot bypass
			// SSRF guards.
			Proxy:                 nil,
			DialContext:           safeDialContext(resolver, cfg.AllowLoopback),
			TLSClientConfig:       tlsConfig,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   ingestTLSHandshakeTimeout,
			ResponseHeaderTimeout: ingestResponseHeaderTimeout,
			ExpectContinueTimeout: time.Second,
			MaxIdleConns:          4,
			IdleConnTimeout:       30 * time.Second,
		}
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= ingestMaxRedirects {
				return fmt.Errorf("stopped after %d redirects", ingestMaxRedirects)
			}
			parsed, err := validateSourceURL(req.URL.String())
			if err != nil {
				return fmt.Errorf("redirect rejected: %w", err)
			}
			if addr, ok := policy.ParseHostAddr(parsed.Hostname()); ok {
				if isBlockedHostAddr(addr, cfg.AllowLoopback) {
					return fmt.Errorf("redirect to %s: %w",
						addr, errRestrictedIngestHost)
				}
			}
			if onVisit != nil {
				onVisit(parsed)
			}
			return nil
		},
	}
	return client, nil
}

func safeDialContext(resolver netIPResolver,
	allowLoopback bool) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, portText, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if _, ok := policy.ParsePort(portText); !ok {
			return nil, fmt.Errorf("invalid port %q", portText)
		}
		dialCtx, cancel := context.WithTimeout(ctx, ingestDialTimeout)
		defer cancel()
		dialer := net.Dialer{
			Timeout:   ingestDialTimeout,
			KeepAlive: 30 * time.Second,
		}
		if addr, ok := policy.ParseHostAddr(host); ok {
			if isBlockedHostAddr(addr, allowLoopback) {
				return nil, fmt.Errorf("%s: %w", addr, errRestrictedIngestHost)
			}
			return dialer.DialContext(dialCtx, network,
				net.JoinHostPort(addr.String(), portText))
		}
		addrs, err := resolver.LookupNetIP(dialCtx,
			lookupNetworkForDial(network), host)
		if err != nil {
			return nil, err
		}
		if err := checkResolvedAddresses(host, addrs, allowLoopback); err != nil {
			return nil, err
		}
		var lastErr error
		for _, addr := range addrs {
			conn, err := dialer.DialContext(dialCtx, network,
				net.JoinHostPort(addr.Unmap().String(), portText))
			if err == nil {
				return conn, nil
			}
			lastErr = err
			if dialCtx.Err() != nil {
				break
			}
		}
		return nil, lastErr
	}
}

func lookupNetworkForDial(network string) string {
	switch network {
	case "tcp4":
		return "ip4"
	case "tcp6":
		return "ip6"
	default:
		return "ip"
	}
}
