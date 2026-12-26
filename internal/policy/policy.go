// Package policy defines the egress allowlist patterns, the matcher, and
// the built-in default list.
package policy

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
)

type Protocol string

const (
	ProtocolTCP Protocol = "tcp"
	ProtocolUDP Protocol = "udp"
	ProtocolAny Protocol = "any"
)

var DefaultPorts = []int{80, 443}

// Pattern is one allowlist entry. A wildcard pattern matches the host and
// all of its subdomains. A prefix pattern matches one IP address or a CIDR
// range.
type Pattern struct {
	Host     string
	Wildcard bool
	Prefix   netip.Prefix
	IsCIDR   bool
	Protocol Protocol
	AllPorts bool
	Ports    []int
}

// ParsePattern accepts hostname, wildcard, IPv4, IPv4 CIDR, bracketed IPv6,
// and bracketed IPv6 CIDR entries with optional `:port` or `:*` and an
// optional `/tcp`, `/udp`, or `/any` protocol suffix.
func ParsePattern(text string) (Pattern, error) {
	entry := strings.TrimSpace(text)
	if entry == "" {
		return Pattern{}, fmt.Errorf("allowlist entry is empty")
	}
	if strings.Contains(entry, "://") ||
		strings.Contains(entry, "@") ||
		hasControlOrWhitespace(entry) {
		return Pattern{}, fmt.Errorf("host pattern %q is not valid. Use a host, "+
			"IP, or CIDR with no scheme, path, or credentials", entry)
	}
	withoutProto, proto := splitProtocolSuffix(entry)
	targetText, portText, hasPort, bracketed, err := splitTargetAndPort(withoutProto, entry)
	if err != nil {
		return Pattern{}, err
	}
	pattern, err := parsePatternTarget(targetText, bracketed, entry)
	if err != nil {
		return Pattern{}, err
	}
	allPorts, ports, err := parsePatternPorts(portText, hasPort, proto, entry)
	if err != nil {
		return Pattern{}, err
	}
	pattern.Protocol = proto
	pattern.AllPorts = allPorts
	pattern.Ports = ports
	return pattern, nil
}

func splitProtocolSuffix(entry string) (string, Protocol) {
	slash := strings.LastIndexByte(entry, '/')
	if slash < 0 {
		return entry, ProtocolTCP
	}
	suffix := strings.ToLower(entry[slash+1:])
	switch suffix {
	case string(ProtocolTCP):
		return entry[:slash], ProtocolTCP
	case string(ProtocolUDP):
		return entry[:slash], ProtocolUDP
	case string(ProtocolAny):
		return entry[:slash], ProtocolAny
	default:
		return entry, ProtocolTCP
	}
}

func splitTargetAndPort(entry, original string) (target, portText string, hasPort, bracketed bool, err error) {
	if strings.HasPrefix(entry, "[") {
		closeBracket := strings.IndexByte(entry, ']')
		if closeBracket < 0 {
			return "", "", false, false, fmt.Errorf(
				"host pattern %q has an unclosed `[`", original)
		}
		target = entry[1:closeBracket]
		rest := entry[closeBracket+1:]
		if rest == "" {
			return target, "", false, true, nil
		}
		if !strings.HasPrefix(rest, ":") {
			return "", "", false, false, fmt.Errorf(
				"host pattern %q is not valid after `]`", original)
		}
		portText = rest[1:]
		if strings.Contains(portText, ":") {
			return "", "", false, false, fmt.Errorf(
				"host pattern %q has more than one `:port` suffix", original)
		}
		return target, portText, true, true, nil
	}
	if strings.ContainsAny(entry, "[]") {
		return "", "", false, false, fmt.Errorf(
			"host pattern %q has misplaced brackets", original)
	}
	target, portText, hasPort = strings.Cut(entry, ":")
	if strings.Contains(portText, ":") {
		return "", "", false, false, fmt.Errorf(
			"host pattern %q has more than one `:port` suffix. "+
				"Wrap IPv6 addresses in `[` and `]`", original)
	}
	return target, portText, hasPort, false, nil
}

func parsePatternTarget(target string, bracketed bool, original string) (Pattern, error) {
	if bracketed {
		return parseBracketedIPv6Target(target, original)
	}
	if strings.Contains(target, "/") {
		prefix, err := netip.ParsePrefix(target)
		if err != nil || !prefix.Addr().Is4() {
			return Pattern{}, fmt.Errorf("host pattern %q is not a valid IPv4 CIDR "+
				"or host name", original)
		}
		return Pattern{
			Prefix: prefix.Masked(),
			IsCIDR: prefix.Bits() < prefix.Addr().BitLen(),
		}, nil
	}
	if addr, err := netip.ParseAddr(target); err == nil {
		if !addr.Is4() {
			return Pattern{}, fmt.Errorf(
				"host pattern %q must wrap IPv6 addresses in `[` and `]`", original)
		}
		return Pattern{Prefix: netip.PrefixFrom(addr, 32)}, nil
	}
	return parseHostnameTarget(target, original)
}

func parseBracketedIPv6Target(target, original string) (Pattern, error) {
	if strings.Contains(target, "/") {
		prefix, err := netip.ParsePrefix(target)
		if err != nil || !prefix.Addr().Is6() || prefix.Addr().Is4In6() || prefix.Addr().Zone() != "" {
			return Pattern{}, fmt.Errorf(
				"host pattern %q is not a valid IPv6 CIDR", original)
		}
		return Pattern{
			Prefix: prefix.Masked(),
			IsCIDR: prefix.Bits() < prefix.Addr().BitLen(),
		}, nil
	}
	addr, err := netip.ParseAddr(target)
	if err != nil || !addr.Is6() || addr.Is4In6() || addr.Zone() != "" {
		return Pattern{}, fmt.Errorf(
			"host pattern %q is not a valid IPv6 address", original)
	}
	return Pattern{Prefix: netip.PrefixFrom(addr, 128)}, nil
}

func parseHostnameTarget(target, original string) (Pattern, error) {
	pattern := Pattern{}
	host := NormalizeHost(target)
	if strings.HasPrefix(host, "*.") {
		pattern.Wildcard = true
		host = host[2:]
	}
	if host == "" || strings.Contains(host, "*") || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return Pattern{}, fmt.Errorf("host pattern %q is not valid. "+
			"A wildcard must be a leading `*.`", original)
	}
	if pattern.Wildcard {
		if _, err := netip.ParseAddr(host); err == nil {
			return Pattern{}, fmt.Errorf(
				"host pattern %q cannot use a wildcard with an IP address", original)
		}
	}
	pattern.Host = host
	return pattern, nil
}

func parsePatternPorts(portText string, hasPort bool, proto Protocol, original string) (bool, []int, error) {
	switch {
	case !hasPort:
		if proto == ProtocolUDP || proto == ProtocolAny {
			return false, nil, fmt.Errorf(
				"host pattern %q with `/%s` must include a `:port` or `:*` suffix",
				original, proto)
		}
		return false, append([]int(nil), DefaultPorts...), nil
	case portText == "*":
		return true, nil, nil
	default:
		port, ok := ParsePort(portText)
		if !ok {
			return false, nil, fmt.Errorf("port %q in %q is not `*` or "+
				"a number from 1 to 65535", portText, original)
		}
		return false, []int{port}, nil
	}
}

// PatternForURL converts a parsed URL into its canonical allowlist pattern.
func PatternForURL(parsed *url.URL) (Pattern, error) {
	if parsed == nil {
		return Pattern{}, errors.New("URL has no host")
	}
	host := parsed.Hostname()
	if host == "" {
		return Pattern{}, fmt.Errorf("URL %q has no host", parsed.String())
	}
	port := parsed.Port()
	var candidate string
	if port != "" && port != "80" && port != "443" {
		candidate = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		candidate = "[" + host + "]"
	} else {
		candidate = host
	}
	return ParsePattern(candidate)
}

func ParseList(r io.Reader) ([]Pattern, error) {
	var patterns []Pattern
	scanner := bufio.NewScanner(r)
	line := 0
	for scanner.Scan() {
		line++
		text := scanner.Text()
		if i := strings.IndexByte(text, '#'); i >= 0 {
			text = text[:i]
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		pattern, err := ParsePattern(text)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		patterns = append(patterns, pattern)
	}
	return patterns, scanner.Err()
}

func ParseFile(path string) ([]Pattern, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	defer file.Close()
	patterns, err := ParseList(file)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	return patterns, nil
}

func ParseStrings(entries []string) ([]Pattern, error) {
	patterns := make([]Pattern, 0, len(entries))
	for i, entry := range entries {
		pattern, err := ParsePattern(entry)
		if err != nil {
			return nil, fmt.Errorf("entry %d: %w", i+1, err)
		}
		patterns = append(patterns, pattern)
	}
	return patterns, nil
}

func (p Pattern) IsIP() bool {
	return p.Prefix.IsValid()
}

func (p Pattern) EffectiveProtocol() Protocol {
	if p.Protocol == "" {
		return ProtocolTCP
	}
	return p.Protocol
}

func (p Pattern) String() string {
	target := p.targetString()
	proto := p.EffectiveProtocol()
	var base string
	switch {
	case p.AllPorts:
		base = target + ":*"
	case len(p.Ports) == 1:
		base = target + ":" + strconv.Itoa(p.Ports[0])
	default:
		base = target
	}
	if proto == ProtocolTCP {
		return base
	}
	return base + "/" + string(proto)
}

func (p Pattern) targetString() string {
	if p.Prefix.IsValid() {
		if p.Prefix.Addr().Is6() {
			if p.IsCIDR {
				return "[" + p.Prefix.String() + "]"
			}
			return "[" + p.Prefix.Addr().String() + "]"
		}
		if p.IsCIDR {
			return p.Prefix.String()
		}
		return p.Prefix.Addr().String()
	}
	if p.Wildcard {
		return "*." + p.Host
	}
	return p.Host
}

func (p Pattern) MatchesProtocol(proto Protocol) bool {
	if proto == "" {
		proto = ProtocolTCP
	}
	own := p.EffectiveProtocol()
	if own == ProtocolAny {
		return true
	}
	return own == proto
}

func (p Pattern) MatchesHost(host string) bool {
	if p.Prefix.IsValid() {
		addr, ok := ParseHostAddr(host)
		return ok && p.Prefix.Contains(addr)
	}
	if _, ok := ParseHostAddr(host); ok {
		return false
	}
	host = NormalizeHost(host)
	if host == p.Host {
		return true
	}
	return p.Wildcard && strings.HasSuffix(host, "."+p.Host)
}

func (p Pattern) MatchesPort(port int) bool {
	if p.AllPorts {
		return true
	}
	for _, allowed := range p.Ports {
		if allowed == port {
			return true
		}
	}
	return false
}

// ParseHostAddr parses a bare or bracketed IP and unmaps IPv4-in-IPv6.
func ParseHostAddr(host string) (netip.Addr, bool) {
	trimmed := strings.TrimSpace(host)
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	addr, err := netip.ParseAddr(trimmed)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// IsRestrictedHostAddr reports whether `addr` points to host loopback,
// link-local, or unspecified ranges that the broker must not dial.
func IsRestrictedHostAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	return addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsUnspecified()
}

// NormalizeHost trims whitespace, folds ASCII case, and drops a trailing dot.
func NormalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

// ParsePort parses a TCP or UDP port number in 1..65535.
func ParsePort(text string) (int, bool) {
	port, err := strconv.Atoi(text)
	if err != nil || port < 1 || port > 65535 {
		return 0, false
	}
	return port, true
}

// SplitHostPort splits `target` into a normalized host (or canonical IP
// address string) and a port in 1..65535. When `defaultPort` is in 1..65535,
// bare hosts and bracketed IPv6 literals without a port use `defaultPort`.
func SplitHostPort(target string, defaultPort int) (host string, port int, ok bool) {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" || hasControlOrWhitespace(trimmed) {
		return "", 0, false
	}
	bracketed := strings.HasPrefix(trimmed, "[")
	hostPart, portText, err := net.SplitHostPort(trimmed)
	if err != nil {
		if defaultPort < 1 || defaultPort > 65535 {
			return "", 0, false
		}
		if bracketed && strings.HasSuffix(trimmed, "]") {
			inner := trimmed[1 : len(trimmed)-1]
			if strings.ContainsAny(inner, "[]") {
				return "", 0, false
			}
			addr, isIP := ParseHostAddr(inner)
			if !isIP || !strings.Contains(inner, ":") {
				return "", 0, false
			}
			return addr.String(), defaultPort, true
		}
		if strings.ContainsAny(trimmed, ":[]") {
			return "", 0, false
		}
		hostPart, port = trimmed, defaultPort
	} else {
		if strings.ContainsAny(hostPart, "[]") {
			return "", 0, false
		}
		parsed, valid := ParsePort(portText)
		if !valid {
			return "", 0, false
		}
		port = parsed
	}
	if addr, isIP := ParseHostAddr(hostPart); isIP {
		if bracketed && !strings.Contains(hostPart, ":") {
			return "", 0, false
		}
		return addr.String(), port, true
	}
	if bracketed {
		return "", 0, false
	}
	normalized := NormalizeHost(hostPart)
	if normalized == "" || strings.ContainsAny(normalized, ":[]") {
		return "", 0, false
	}
	return normalized, port, true
}

// FormatHostPort joins `host` and `port`. It omits `port` when `port` equals
// `defaultPort` and wraps IPv6 literals in brackets.
func FormatHostPort(host string, port, defaultPort int) string {
	if addr, ok := ParseHostAddr(host); ok {
		if port == defaultPort {
			if addr.Is6() {
				return "[" + addr.String() + "]"
			}
			return addr.String()
		}
		return net.JoinHostPort(addr.String(), strconv.Itoa(port))
	}
	if port == defaultPort {
		return host
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func hasControlOrWhitespace(text string) bool {
	return strings.IndexFunc(text, func(r rune) bool {
		return r <= ' ' || r == 0x7f
	}) >= 0
}

// Decision is the result of an allowlist lookup. HostKnown is true when a
// pattern matches the host or IP, even when the port or protocol does not
// match. Suggested holds the entry that allows a refused request.
type Decision struct {
	Allowed          bool
	HostKnown        bool
	ProtocolMismatch bool
	Suggested        string
}

type AllowList struct {
	patterns []Pattern
}

func NewAllowList(lists ...[]Pattern) *AllowList {
	seen := map[string]bool{}
	list := &AllowList{}
	for _, patterns := range lists {
		for _, pattern := range patterns {
			key := pattern.String()
			if seen[key] {
				continue
			}
			seen[key] = true
			list.patterns = append(list.patterns, pattern)
		}
	}
	return list
}

func (a *AllowList) Strings() []string {
	out := make([]string, 0, len(a.patterns))
	for _, pattern := range a.patterns {
		out = append(out, pattern.String())
	}
	return out
}

func (a *AllowList) Patterns() []Pattern {
	out := make([]Pattern, len(a.patterns))
	for i, pattern := range a.patterns {
		copied := pattern
		if len(pattern.Ports) > 0 {
			copied.Ports = append([]int(nil), pattern.Ports...)
		}
		out[i] = copied
	}
	return out
}

func (a *AllowList) Allows(host string, port int) Decision {
	return a.AllowsProtocol(host, port, ProtocolTCP)
}

func (a *AllowList) AllowsProtocol(host string, port int, proto Protocol) Decision {
	if proto == "" {
		proto = ProtocolTCP
	}
	hostKnown := false
	protoMatched := false
	for _, pattern := range a.patterns {
		if !pattern.MatchesHost(host) {
			continue
		}
		hostKnown = true
		if !pattern.MatchesProtocol(proto) {
			continue
		}
		protoMatched = true
		if pattern.MatchesPort(port) {
			return Decision{Allowed: true, HostKnown: true}
		}
	}
	if !hostKnown {
		return Decision{}
	}
	return Decision{
		Allowed:          false,
		HostKnown:        true,
		ProtocolMismatch: !protoMatched,
		Suggested:        formatSuggestedEntry(host, port, proto),
	}
}

func formatSuggestedEntry(host string, port int, proto Protocol) string {
	target := NormalizeHost(host)
	if addr, ok := ParseHostAddr(host); ok {
		if addr.Is6() {
			target = "[" + addr.String() + "]"
		} else {
			target = addr.String()
		}
	}
	base := target + ":" + strconv.Itoa(port)
	if proto == ProtocolUDP || proto == ProtocolAny {
		return base + "/" + string(proto)
	}
	return base
}

// HostMatches reports whether any hostname pattern matches `host`.
// IP and CIDR patterns are excluded so DNS does not allocate sentinels
// for numeric IP literals.
func (a *AllowList) HostMatches(host string) bool {
	for _, pattern := range a.patterns {
		if pattern.IsIP() {
			continue
		}
		if pattern.MatchesHost(host) {
			return true
		}
	}
	return false
}

func DefaultFloor() []Pattern {
	entries := []string{
		"github.com",
		"*.github.com",
		"*.githubusercontent.com",
		"ghcr.io",
		"deb.debian.org",
		"security.debian.org",
		"mise.jdx.dev",
		"mise-versions.jdx.dev",
	}
	patterns, err := ParseStrings(entries)
	if err != nil {
		panic("policy: default floor does not parse: " + err.Error())
	}
	return patterns
}
