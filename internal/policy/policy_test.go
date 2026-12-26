package policy

import (
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParsePattern(t *testing.T) {
	cases := []struct {
		in       string
		want     string
		proto    Protocol
		wildcard bool
		isIP     bool
		isCIDR   bool
		all      bool
		ports    []int
		fails    bool
	}{
		{in: "example.com", want: "example.com", proto: ProtocolTCP, ports: []int{80, 443}},
		{in: "Example.COM.", want: "example.com", proto: ProtocolTCP, ports: []int{80, 443}},
		{in: "example.com/tcp", want: "example.com", proto: ProtocolTCP, ports: []int{80, 443}},
		{in: "example.com/TCP", want: "example.com", proto: ProtocolTCP, ports: []int{80, 443}},
		{in: "*.example.com", want: "*.example.com", proto: ProtocolTCP, wildcard: true, ports: []int{80, 443}},
		{in: "example.com:8443", want: "example.com:8443", proto: ProtocolTCP, ports: []int{8443}},
		{in: "example.com:8443/tcp", want: "example.com:8443", proto: ProtocolTCP, ports: []int{8443}},
		{in: "*.example.com:8081", want: "*.example.com:8081", proto: ProtocolTCP, wildcard: true, ports: []int{8081}},
		{in: "example.com:*", want: "example.com:*", proto: ProtocolTCP, all: true},
		{in: "example.com:*/tcp", want: "example.com:*", proto: ProtocolTCP, all: true},
		{in: "time.cloudflare.com:123/udp", want: "time.cloudflare.com:123/udp", proto: ProtocolUDP, ports: []int{123}},
		{in: "quic.example.com:443/any", want: "quic.example.com:443/any", proto: ProtocolAny, ports: []int{443}},
		{in: "*.media.example.com:*/udp", want: "*.media.example.com:*/udp", proto: ProtocolUDP, wildcard: true, all: true},
		{in: "1.1.1.1", want: "1.1.1.1", proto: ProtocolTCP, isIP: true, ports: []int{80, 443}},
		{in: "1.1.1.1:53/udp", want: "1.1.1.1:53/udp", proto: ProtocolUDP, isIP: true, ports: []int{53}},
		{in: "1.1.1.1:443/any", want: "1.1.1.1:443/any", proto: ProtocolAny, isIP: true, ports: []int{443}},
		{in: "10.0.0.0/24", want: "10.0.0.0/24", proto: ProtocolTCP, isIP: true, isCIDR: true, ports: []int{80, 443}},
		{in: "10.0.0.0/24/tcp", want: "10.0.0.0/24", proto: ProtocolTCP, isIP: true, isCIDR: true, ports: []int{80, 443}},
		{in: "10.0.0.5/24:5432", want: "10.0.0.0/24:5432", proto: ProtocolTCP, isIP: true, isCIDR: true, ports: []int{5432}},
		{in: "10.0.0.0/24:53/udp", want: "10.0.0.0/24:53/udp", proto: ProtocolUDP, isIP: true, isCIDR: true, ports: []int{53}},
		{in: "10.0.0.0/24:*/any", want: "10.0.0.0/24:*/any", proto: ProtocolAny, isIP: true, isCIDR: true, all: true},
		{in: "10.0.0.1/32:53/udp", want: "10.0.0.1:53/udp", proto: ProtocolUDP, isIP: true, isCIDR: false, ports: []int{53}},
		{in: "[2606:4700:4700::1111]", want: "[2606:4700:4700::1111]", proto: ProtocolTCP, isIP: true, ports: []int{80, 443}},
		{in: "[2606:4700:4700::1111/128]:53/udp", want: "[2606:4700:4700::1111]:53/udp", proto: ProtocolUDP, isIP: true, isCIDR: false, ports: []int{53}},
		{in: "[2606:4700:4700::1111]:53/udp", want: "[2606:4700:4700::1111]:53/udp", proto: ProtocolUDP, isIP: true, ports: []int{53}},
		{in: "[2001:db8::/32]", want: "[2001:db8::/32]", proto: ProtocolTCP, isIP: true, isCIDR: true, ports: []int{80, 443}},
		{in: "[2001:db8::1/32]:443/any", want: "[2001:db8::/32]:443/any", proto: ProtocolAny, isIP: true, isCIDR: true, ports: []int{443}},
		{in: "[2001:db8::/32]:*/udp", want: "[2001:db8::/32]:*/udp", proto: ProtocolUDP, isIP: true, isCIDR: true, all: true},
		{in: "example.com/udp", fails: true},
		{in: "example.com/any", fails: true},
		{in: "10.0.0.0/24/udp", fails: true},
		{in: "10.0.0.0/24/any", fails: true},
		{in: "[2001:db8::/32]/udp", fails: true},
		{in: "https://example.com", fails: true},
		{in: "tcp://example.com:443", fails: true},
		{in: "example.com/path", fails: true},
		{in: "example.com:443/sctp", fails: true},
		{in: "example.com:443/tcp/udp", fails: true},
		{in: "user@example.com", fails: true},
		{in: "example.com\r\nbad.com", fails: true},
		{in: "example.com\x00bad", fails: true},
		{in: "example.com:0", fails: true},
		{in: "example.com:70000", fails: true},
		{in: "example.com:abc", fails: true},
		{in: ":443", fails: true},
		{in: "*", fails: true},
		{in: "foo.*.com", fails: true},
		{in: "*.1.1.1.1", fails: true},
		{in: "", fails: true},
		{in: "::1", fails: true},
		{in: "[1.1.1.1]:443", fails: true},
		{in: "[::ffff:1.1.1.1]:443", fails: true},
		{in: "[fe80::1%eth0]:443", fails: true},
		{in: "[2001:db8::1", fails: true},
		{in: "10.0.0.0/99:53/udp", fails: true},
		{in: "[2001:db8::/129]:53/udp", fails: true},
	}
	for _, c := range cases {
		got, err := ParsePattern(c.in)
		if c.fails {
			if err == nil {
				t.Errorf("ParsePattern(%q) error = nil, want an error", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParsePattern(%q) error = %v, want nil", c.in, err)
			continue
		}
		if got.String() != c.want || got.EffectiveProtocol() != c.proto ||
			got.Wildcard != c.wildcard || got.IsIP() != c.isIP ||
			got.IsCIDR != c.isCIDR || got.AllPorts != c.all {
			t.Errorf("ParsePattern(%q) = %+v (str=%q), want %s", c.in, got, got.String(), c.want)
		}
		if !c.all && !slices.Equal(got.Ports, c.ports) {
			t.Errorf("ParsePattern(%q) ports = %v, want %v", c.in, got.Ports, c.ports)
		}
	}
}

func TestAllows(t *testing.T) {
	patterns, err := ParseStrings([]string{
		"example.com",
		"*.wild.org:8081",
		"any.net:*",
		"time.cloudflare.com:123/udp",
		"quic.example.com:443/any",
		"10.0.0.0/24:53/udp",
		"192.0.2.10:5432",
		"[2001:db8::/32]:443/any",
	})
	if err != nil {
		t.Fatal(err)
	}
	list := NewAllowList(patterns)
	cases := []struct {
		host     string
		port     int
		proto    Protocol
		allow    bool
		known    bool
		mismatch bool
		suggest  string
	}{
		{"example.com", 443, ProtocolTCP, true, true, false, ""},
		{"example.com", 80, ProtocolTCP, true, true, false, ""},
		{"example.com", 22, ProtocolTCP, false, true, false, "example.com:22"},
		{"example.com", 443, ProtocolUDP, false, true, true, "example.com:443/udp"},
		{"www.example.com", 443, ProtocolTCP, false, false, false, ""},
		{"wild.org", 8081, ProtocolTCP, true, true, false, ""},
		{"a.wild.org", 8081, ProtocolTCP, true, true, false, ""},
		{"a.b.wild.org", 8081, ProtocolTCP, true, true, false, ""},
		{"a.wild.org", 443, ProtocolTCP, false, true, false, "a.wild.org:443"},
		{"evilwild.org", 8081, ProtocolTCP, false, false, false, ""},
		{"any.net", 5432, ProtocolTCP, true, true, false, ""},
		{"ANY.NET.", 22, ProtocolTCP, true, true, false, ""},
		{"unknown.example", 443, ProtocolTCP, false, false, false, ""},
		{"time.cloudflare.com", 123, ProtocolUDP, true, true, false, ""},
		{"time.cloudflare.com", 123, ProtocolTCP, false, true, true, "time.cloudflare.com:123"},
		{"quic.example.com", 443, ProtocolTCP, true, true, false, ""},
		{"quic.example.com", 443, ProtocolUDP, true, true, false, ""},
		{"10.0.0.42", 53, ProtocolUDP, true, true, false, ""},
		{"10.0.0.42", 53, ProtocolTCP, false, true, true, "10.0.0.42:53"},
		{"10.0.0.42", 80, ProtocolUDP, false, true, false, "10.0.0.42:80/udp"},
		{"10.0.1.1", 53, ProtocolUDP, false, false, false, ""},
		{"192.0.2.10", 5432, ProtocolTCP, true, true, false, ""},
		{"2001:db8::1", 443, ProtocolTCP, true, true, false, ""},
		{"[2001:db8::1]", 443, ProtocolUDP, true, true, false, ""},
		{"2001:db8::1", 80, ProtocolUDP, false, true, false, "[2001:db8::1]:80/udp"},
	}
	for _, c := range cases {
		got := list.AllowsProtocol(c.host, c.port, c.proto)
		if got.Allowed != c.allow || got.HostKnown != c.known ||
			got.ProtocolMismatch != c.mismatch || got.Suggested != c.suggest {
			t.Errorf("AllowsProtocol(%q, %d, %s) = %+v, want allowed=%v known=%v mismatch=%v suggest=%q",
				c.host, c.port, c.proto, got, c.allow, c.known, c.mismatch, c.suggest)
		}
	}
}

func TestIsRestrictedHostAddr(t *testing.T) {
	restricted := []string{
		"127.0.0.1",
		"127.99.0.1",
		"::1",
		"::ffff:127.0.0.1",
		"169.254.169.254",
		"fe80::1",
		"::ffff:169.254.0.1",
		"0.0.0.0",
		"::",
		"224.0.0.251",
		"ff02::1",
	}
	for _, raw := range restricted {
		addr := netip.MustParseAddr(raw)
		if !IsRestrictedHostAddr(addr) {
			t.Errorf("IsRestrictedHostAddr(%s) = false, want true", raw)
		}
	}
	allowed := []string{
		"1.1.1.1",
		"10.0.0.5",
		"172.16.0.1",
		"192.168.1.1",
		"2606:4700:4700::1111",
		"fd00::1",
	}
	for _, raw := range allowed {
		addr := netip.MustParseAddr(raw)
		if IsRestrictedHostAddr(addr) {
			t.Errorf("IsRestrictedHostAddr(%s) = true, want false", raw)
		}
	}
}

func TestParseListAndUnion(t *testing.T) {
	text := "# floor\nexample.com\n\nexample.com # again\nother.org:8443\n10.0.0.0/24:53/udp\n"
	patterns, err := ParseList(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if len(patterns) != 4 {
		t.Fatalf("ParseList = %d patterns, want 4", len(patterns))
	}
	list := NewAllowList(patterns, DefaultFloor())
	if got := len(list.Strings()); got != 3+len(DefaultFloor()) {
		t.Errorf("NewAllowList = %d patterns, want %d", got, 3+len(DefaultFloor()))
	}
	if _, err := ParseList(strings.NewReader("ok.com\nbad host\n")); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("ParseList error = %v, want line 2", err)
	}
}

func TestHostMatchesExcludesIPPatterns(t *testing.T) {
	patterns, err := ParseStrings([]string{"example.com", "1.1.1.1:53/udp", "10.0.0.0/24:443"})
	if err != nil {
		t.Fatal(err)
	}
	list := NewAllowList(patterns)
	if !list.HostMatches("example.com") {
		t.Fatal("HostMatches(example.com) = false, want true")
	}
	if list.HostMatches("1.1.1.1") {
		t.Fatal("HostMatches(1.1.1.1) = true, want false")
	}
	if list.HostMatches("10.0.0.5") {
		t.Fatal("HostMatches(10.0.0.5) = true, want false")
	}
}

func TestParseFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress-allow")
	patterns, err := ParseFile(path)
	if err != nil || patterns != nil {
		t.Fatalf("ParseFile(absent) = %v, %v, want nil, nil", patterns, err)
	}
	if err := os.WriteFile(path, []byte("# comment\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	patterns, err = ParseFile(path)
	if err != nil || patterns != nil {
		t.Fatalf("ParseFile(empty) = %v, %v, want nil, nil", patterns, err)
	}
	if err := os.WriteFile(path, []byte("example.com\nhost.test:8443\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	patterns, err = ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if len(patterns) != 2 || patterns[0].Host != "example.com" || !patterns[1].MatchesPort(8443) {
		t.Fatalf("ParseFile = %v, want two patterns", patterns)
	}
	if err := os.WriteFile(path, []byte("https://example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseFile(path); err == nil {
		t.Error("ParseFile(invalid) error = nil, want an error")
	}
}

func TestSplitHostPortAndFormat(t *testing.T) {
	valid := []struct {
		target      string
		defaultPort int
		host        string
		port        int
	}{
		{"api.example.com", 443, "api.example.com", 443},
		{"API.Example.COM.:8443", 443, "api.example.com", 8443},
		{"[2001:db8::1]", 443, "2001:db8::1", 443},
		{"[2001:db8::1]:8443", 443, "2001:db8::1", 8443},
		{"[2001:db8::1]:53", 0, "2001:db8::1", 53},
		{"[::ffff:192.0.2.1]:443", 443, "192.0.2.1", 443},
	}
	for _, tc := range valid {
		host, port, ok := SplitHostPort(tc.target, tc.defaultPort)
		if !ok || host != tc.host || port != tc.port {
			t.Errorf("SplitHostPort(%q, %d) = (%q, %d, %v), want (%q, %d, true)",
				tc.target, tc.defaultPort, host, port, ok, tc.host, tc.port)
		}
	}
	invalid := []struct {
		target      string
		defaultPort int
	}{
		{"", 443},
		{"api.example.com", 0},
		{"api.example.com:0", 443},
		{"api.example.com:65536", 443},
		{"api.example.com:abc", 443},
		{"2001:db8::1", 443},
		{"[127.0.0.1]", 443},
		{"[127.0.0.1]:8080", 443},
		{"[example.com]", 443},
		{"[example.com]:443", 443},
		{"[[::1]]", 443},
		{"[[2001:db8::1]]", 443},
		{":443", 443},
		{"api example.com:443", 443},
	}
	for _, tc := range invalid {
		if host, port, ok := SplitHostPort(tc.target, tc.defaultPort); ok {
			t.Errorf("SplitHostPort(%q, %d) = (%q, %d, true), want false",
				tc.target, tc.defaultPort, host, port)
		}
	}
	if got := FormatHostPort("2001:db8::1", 443, 443); got != "[2001:db8::1]" {
		t.Errorf("FormatHostPort(v6 default) = %q", got)
	}
	if got := FormatHostPort("2001:db8::1", 8443, 443); got != "[2001:db8::1]:8443" {
		t.Errorf("FormatHostPort(v6 custom) = %q", got)
	}
	if got := FormatHostPort("[2001:db8::1]", 8443, 443); got != "[2001:db8::1]:8443" {
		t.Errorf("FormatHostPort(bracketed v6 custom) = %q", got)
	}
	if got := FormatHostPort("[2001:db8::1]", 443, 443); got != "[2001:db8::1]" {
		t.Errorf("FormatHostPort(bracketed v6 default) = %q", got)
	}
}

func TestPatternForURL(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"https://api.example.com/v1/items", "api.example.com"},
		{"http://example.com:80/a", "example.com"},
		{"https://example.com:8443/a", "example.com:8443"},
		{"https://[2001:db8::1]/a", "[2001:db8::1]"},
		{"https://[2001:db8::1]:8443/a", "[2001:db8::1]:8443"},
	}
	for _, tc := range cases {
		parsed, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", tc.raw, err)
		}
		got, err := PatternForURL(parsed)
		if err != nil || got.String() != tc.want {
			t.Errorf("PatternForURL(%q) = %q, %v, want %q",
				tc.raw, got.String(), err, tc.want)
		}
	}
	if _, err := PatternForURL(nil); err == nil || strings.Contains(err.Error(), "<nil>") {
		t.Errorf("PatternForURL(nil) = %v, want clean error", err)
	}
}
