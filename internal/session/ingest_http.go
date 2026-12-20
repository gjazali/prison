package session

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"prison/internal/policy"
)

const (
	ingestDialTimeout           = 15 * time.Second
	ingestTLSHandshakeTimeout   = 15 * time.Second
	ingestResponseHeaderTimeout = 30 * time.Second
	ingestProbeTimeout          = 20 * time.Second
	ingestMaxRedirects          = 10
	ingestProbeReadLimit        = 4096
	ingestHeadReadLimit         = 256
)

var errRestrictedIngestHost = errors.New("destination resolves to a restricted host address")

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

type urlClassification struct {
	Kind              SourceKind
	URL               string
	GitEgressPatterns []string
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
		return nil, fmt.Errorf("source URL %q must not contain an IPv6 zone",
			raw)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("source URL must not contain credentials")
	}
	if portText := parsed.Port(); portText != "" {
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("source URL %q has an invalid port %q",
				raw, portText)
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
	if len(addrs) == 0 {
		return fmt.Errorf("no IP addresses found for %s", host)
	}
	for _, addr := range addrs {
		if isBlockedHostAddr(addr, cfg.AllowLoopback) {
			return fmt.Errorf("%s (%s): %w",
				host, addr.Unmap(), errRestrictedIngestHost)
		}
	}
	return nil
}

func newSafeHTTPClient(cfg ingestHTTPConfig,
	onVisit func(*url.URL)) (*http.Client, error) {
	transport := cfg.transport
	if transport == nil {
		tlsConfig := cfg.TLSConfig
		if tlsConfig == nil {
			var err error
			tlsConfig, err = loadIngestTLSConfig()
			if err != nil {
				return nil, err
			}
		}
		resolver := cfg.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		transport = &http.Transport{
			// Keep `Proxy` nil so environment proxy variables cannot bypass SSRF guards.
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
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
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
		if len(addrs) == 0 {
			return nil, fmt.Errorf("no IP addresses found for %s", host)
		}
		for _, addr := range addrs {
			if isBlockedHostAddr(addr, allowLoopback) {
				return nil, fmt.Errorf("%s (%s): %w",
					host, addr.Unmap(), errRestrictedIngestHost)
			}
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

func loadIngestTLSConfig() (*tls.Config, error) {
	certPath := strings.TrimSpace(os.Getenv("SSL_CERT_FILE"))
	if certPath == "" {
		return nil, nil
	}
	pemData, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("cannot read SSL_CERT_FILE %s: %w",
			certPath, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("SSL_CERT_FILE %s has no valid certificates",
			certPath)
	}
	return &tls.Config{RootCAs: pool}, nil
}

func classifyURL(ctx context.Context, rawURL string, forceDownload bool,
	cfg ingestHTTPConfig) (urlClassification, error) {
	parsed, err := validateSourceURL(rawURL)
	if err != nil {
		return urlClassification{}, err
	}
	if err := checkURLHostAddresses(ctx, parsed, cfg); err != nil {
		return urlClassification{}, err
	}
	if forceDownload || parsed.RawQuery != "" ||
		hasArchiveOrPackageExtension(parsed.Path) {
		return urlClassification{
			Kind: SourceKindDownload,
			URL:  parsed.String(),
		}, nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, ingestProbeTimeout)
	defer cancel()

	smartHosts, isSmartGit, err := runGitProbe(probeCtx, cfg, parsed,
		probeSmartGitHTTP)
	if err != nil {
		return urlClassification{}, err
	}
	if isSmartGit {
		return urlClassification{
			Kind:              SourceKindGit,
			URL:               parsed.String(),
			GitEgressPatterns: smartHosts,
		}, nil
	}

	if strings.HasSuffix(strings.ToLower(strings.TrimRight(parsed.Path, "/")),
		".git") {
		dumbHosts, isDumbGit, err := runGitProbe(probeCtx, cfg, parsed,
			probeDumbGitHead)
		if err != nil {
			return urlClassification{}, err
		}
		if isDumbGit {
			return urlClassification{
				Kind:              SourceKindGit,
				URL:               parsed.String(),
				GitEgressPatterns: dumbHosts,
			}, nil
		}
	}

	return urlClassification{
		Kind: SourceKindDownload,
		URL:  parsed.String(),
	}, nil
}

func runGitProbe(ctx context.Context, cfg ingestHTTPConfig, parsed *url.URL,
	probe func(context.Context, *http.Client, *url.URL) (bool, error),
) ([]string, bool, error) {
	var visitedMu sync.Mutex
	var visitedHosts []string
	recordHost := func(u *url.URL) {
		pattern, err := egressPatternForURL(u)
		if err != nil {
			return
		}
		visitedMu.Lock()
		defer visitedMu.Unlock()
		for _, existing := range visitedHosts {
			if existing == pattern {
				return
			}
		}
		visitedHosts = append(visitedHosts, pattern)
	}
	recordHost(parsed)

	client, err := newSafeHTTPClient(cfg, recordHost)
	if err != nil {
		return nil, false, err
	}
	defer client.CloseIdleConnections()

	matched, err := probe(ctx, client, parsed)
	if err != nil || !matched {
		return nil, false, err
	}
	visitedMu.Lock()
	hosts := append([]string(nil), visitedHosts...)
	visitedMu.Unlock()
	return hosts, true, nil
}

func probeSmartGitHTTP(ctx context.Context, client *http.Client,
	base *url.URL) (bool, error) {
	probeURL := *base
	probeURL.Path = strings.TrimRight(base.Path, "/") + "/info/refs"
	probeURL.RawPath = ""
	probeURL.RawQuery = "service=git-upload-pack"
	probeURL.Fragment = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		probeURL.String(), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "prison")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, ingestProbeReadLimit))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return false, nil
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return false, nil
	}
	return strings.EqualFold(mediaType,
		"application/x-git-upload-pack-advertisement"), nil
}

func probeDumbGitHead(ctx context.Context, client *http.Client,
	base *url.URL) (bool, error) {
	headURL := *base
	headURL.Path = strings.TrimRight(base.Path, "/") + "/HEAD"
	headURL.RawPath = ""
	headURL.RawQuery = ""
	headURL.Fragment = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		headURL.String(), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "prison")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, ingestHeadReadLimit))
		return false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, ingestHeadReadLimit))
	if err != nil {
		return false, err
	}
	text := strings.TrimSpace(string(body))
	return strings.HasPrefix(text, "ref: ") || isGitObjectID(text), nil
}

func isGitObjectID(text string) bool {
	if len(text) != 40 && len(text) != 64 {
		return false
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		isHex := (c >= '0' && c <= '9') ||
			(c >= 'a' && c <= 'f') ||
			(c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

var archiveAndPackageSuffixes = []string{
	".tar.gz", ".tgz",
	".tar.xz", ".txz",
	".tar.bz2", ".tbz2", ".tbz",
	".tar.zst", ".tar.zstd", ".tzst",
	".tar", ".zip",
	".gz", ".xz", ".bz2", ".zst", ".zstd",
	".whl", ".crate", ".deb", ".rpm",
}

func hasArchiveOrPackageExtension(urlPath string) bool {
	lower := strings.ToLower(strings.TrimRight(urlPath, "/"))
	for _, suffix := range archiveAndPackageSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func egressPatternForURL(u *url.URL) (string, error) {
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("URL %q has no host", u.String())
	}
	port := u.Port()
	var candidate string
	if port != "" && port != "80" && port != "443" {
		candidate = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		candidate = "[" + host + "]"
	} else {
		candidate = host
	}
	pattern, err := policy.ParsePattern(candidate)
	if err != nil {
		return "", err
	}
	return pattern.String(), nil
}

func filenameFromHTTPResponse(resp *http.Response,
	fallbackURL *url.URL) string {
	if resp != nil {
		if cd := resp.Header.Get("Content-Disposition"); cd != "" {
			if _, params, err := mime.ParseMediaType(cd); err == nil {
				if name := cleanBasename(params["filename"]); name != "" {
					return name
				}
			}
		}
		if resp.Request != nil && resp.Request.URL != nil {
			if name := filenameFromURL(resp.Request.URL); name != "" {
				return name
			}
		}
	}
	if fallbackURL != nil {
		if name := filenameFromURL(fallbackURL); name != "" {
			return name
		}
	}
	return "download"
}

func filenameFromURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	trimmed := strings.TrimRight(u.Path, "/")
	if trimmed == "" || trimmed == "/" {
		return ""
	}
	return cleanBasename(path.Base(trimmed))
}

func cleanBasename(raw string) string {
	segments := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	if len(segments) == 0 {
		return ""
	}
	name := strings.TrimSpace(segments[len(segments)-1])
	if name == "" || name == "." || name == ".." {
		return ""
	}
	return name
}
