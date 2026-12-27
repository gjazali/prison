package egress

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"prison/internal/policy"
)

func TestFirewallRulesV4(t *testing.T) {
	patterns, err := policy.ParseStrings([]string{
		"10.0.0.0/24:5432",
		"1.1.1.1:53/udp",
		"192.0.2.10:443/any",
	})
	if err != nil {
		t.Fatal(err)
	}
	rules := firewallRulesV4(firewallSpec{
		gateway:      netip.MustParseAddr("192.168.198.1"),
		brokerPort:   8787,
		gatewayPorts: []int{2049},
		tproxyV4:     true,
		tproxyV6:     true,
		ipv6NAT:      true,
		ipPatterns:   patterns,
	})
	for _, want := range []string{
		":OUTPUT DROP [0:0]",
		"-A INPUT -s 192.168.198.1 -j ACCEPT",
		"-A OUTPUT -d 192.168.198.1 -p tcp --dport 8787 -j ACCEPT",
		"-A OUTPUT -d 192.168.198.1 -p tcp --dport 2049 -j ACCEPT",
		"-A OUTPUT -m mark --mark 0x1 -j ACCEPT",
		"-A OUTPUT -m mark --mark 0x2 -j ACCEPT",
		"-A OUTPUT -d 127.99.0.0/16 -p tcp -j REDIRECT --to-ports 8790",
		"-A OUTPUT -d 10.0.0.0/24 -p tcp --dport 5432 -j REDIRECT --to-ports 8790",
		"-A OUTPUT -d 192.0.2.10/32 -p tcp --dport 443 -j REDIRECT --to-ports 8790",
		"-A PREROUTING -i lo -p udp -m mark --mark 0x1 -j TPROXY --on-port 8791 --on-ip 127.0.0.1 --tproxy-mark 0x1",
		"-A OUTPUT -d 127.99.0.0/16 -p udp -j MARK --set-mark 0x1",
		"-A OUTPUT -d 1.1.1.1/32 -p udp --dport 53 -j MARK --set-mark 0x1",
		"-A OUTPUT -d 192.0.2.10/32 -p udp --dport 443 -j MARK --set-mark 0x1",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("firewallRulesV4() missing %q:\n%s", want, rules)
		}
	}
	if strings.Count(rules, "COMMIT") != 3 {
		t.Errorf("firewallRulesV4() = %s, want 3 COMMIT lines", rules)
	}
	reject := strings.Index(rules, "REJECT --reject-with tcp-reset")
	port := strings.Index(rules, "--dport 2049")
	if reject < port {
		t.Errorf("reject rule index = %d, want after %d", reject, port)
	}
}

func TestFirewallRulesV6(t *testing.T) {
	patterns, err := policy.ParseStrings([]string{
		"[2001:db8::/32]:443/any",
		"[2606:4700:4700::1111]:53/udp",
	})
	if err != nil {
		t.Fatal(err)
	}
	rules := firewallRulesV6(firewallSpec{
		tproxyV6:   true,
		ipv6NAT:    true,
		ipPatterns: patterns,
	})
	for _, want := range []string{
		"-A OUTPUT -p ipv6-icmp -j ACCEPT",
		"-A OUTPUT -d 2001:db8::/32 -p tcp --dport 443 -j REDIRECT --to-ports 8790",
		"-A PREROUTING -i lo -p udp -m mark --mark 0x1 -j TPROXY --on-port 8791 --on-ip ::1 --tproxy-mark 0x1",
		"-A OUTPUT -d 2001:db8::/32 -p udp --dport 443 -j MARK --set-mark 0x1",
		"-A OUTPUT -d 2606:4700:4700::1111/128 -p udp --dport 53 -j MARK --set-mark 0x1",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("firewallRulesV6() missing %q:\n%s", want, rules)
		}
	}
}

func TestFirewallRulesLoopbackOnly(t *testing.T) {
	spec := firewallSpec{
		loopbackOnly: true,
		tproxyV4:     true,
		tproxyV6:     true,
		ipv6NAT:      true,
	}
	v4 := firewallRulesV4(spec)
	for _, want := range []string{
		":OUTPUT DROP [0:0]",
		"-A INPUT -i lo -j ACCEPT",
		"-A OUTPUT -o lo -d 127.0.0.0/8 -j ACCEPT",
		"-A OUTPUT -d 127.99.0.0/16 -p tcp -j REDIRECT --to-ports 8790",
		"-A OUTPUT -d 127.99.0.0/16 -p udp -j MARK --set-mark 0x1",
		"-A OUTPUT -p tcp -j REJECT --reject-with tcp-reset",
	} {
		if !strings.Contains(v4, want) {
			t.Errorf("firewallRulesV4(loopback) missing %q:\n%s", want, v4)
		}
	}
	if strings.Contains(v4, "--dport 8787") || strings.Contains(v4, "--dport 67") {
		t.Errorf("firewallRulesV4(loopback) unexpectedly opened gateway ports:\n%s", v4)
	}
	v6 := firewallRulesV6(spec)
	if strings.Contains(v6, "ipv6-icmp") {
		t.Errorf("firewallRulesV6(loopback) unexpectedly allowed ipv6-icmp:\n%s", v6)
	}
}

func TestFirewallIPPatternHelpers(t *testing.T) {
	patterns, err := policy.ParseStrings([]string{
		"example.com:443",
		"10.0.0.0/24:443",
		"10.0.0.0/24:8443",
		"[2001:db8::/32]:443",
	})
	if err != nil {
		t.Fatal(err)
	}
	ipPatterns := extractIPPatterns(policy.NewAllowList(patterns))
	if len(ipPatterns) != 3 {
		t.Fatalf("extractIPPatterns() = %d, want 3", len(ipPatterns))
	}
	fp := ipPatternsFingerprint(ipPatterns)
	if fp == "" || ipPatternsFingerprint(nil) != "" {
		t.Fatalf("ipPatternsFingerprint() = %q", fp)
	}
	v4, v6 := collectRoutePrefixes(ipPatterns)
	wantV4 := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")}
	wantV6 := []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}
	if !slices.Equal(v4, wantV4) || !slices.Equal(v6, wantV6) {
		t.Fatalf("collectRoutePrefixes() = (%v, %v), want (%v, %v)",
			v4, v6, wantV4, wantV6)
	}
}

func TestFirewallRulesSplitTProxyV4AndV6(t *testing.T) {
	patterns, err := policy.ParseStrings([]string{
		"1.1.1.1:53/udp",
		"[2606:4700:4700::1111]:53/udp",
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := firewallSpec{
		loopbackOnly: true,
		tproxyV4:     true,
		tproxyV6:     false,
		ipv6NAT:      true,
		ipPatterns:   patterns,
	}
	v4 := firewallRulesV4(spec)
	for _, want := range []string{
		"-A OUTPUT -m mark --mark 0x1 -j ACCEPT",
		"*mangle",
		"-j TPROXY --on-port 8791 --on-ip 127.0.0.1",
	} {
		if !strings.Contains(v4, want) {
			t.Errorf("firewallRulesV4() missing %q:\n%s", want, v4)
		}
	}
	v6 := firewallRulesV6(spec)
	for _, forbidden := range []string{
		"-A OUTPUT -m mark --mark 0x1 -j ACCEPT",
		"*mangle",
		"TPROXY",
		"--set-mark 0x1",
	} {
		if strings.Contains(v6, forbidden) {
			t.Errorf("firewallRulesV6(tproxyV6=false) unexpectedly contains %q:\n%s",
				forbidden, v6)
		}
	}
	if !strings.Contains(v6, "*nat") {
		t.Errorf("firewallRulesV6(tproxyV6=false, ipv6NAT=true) missing *nat:\n%s", v6)
	}

	flushedV4 := firewallRulesV4(firewallSpec{
		loopbackOnly:  true,
		tproxyV4:      false,
		flushMangleV4: true,
	})
	if !strings.Contains(flushedV4, "*mangle\n:PREROUTING ACCEPT [0:0]") ||
		strings.Contains(flushedV4, "TPROXY") ||
		strings.Contains(flushedV4, "--set-mark 0x1") ||
		strings.Contains(flushedV4, "--mark 0x1 -j ACCEPT") {
		t.Errorf("firewallRulesV4(flushMangleV4) unexpected rules:\n%s", flushedV4)
	}

	flushedV6 := firewallRulesV6(firewallSpec{
		loopbackOnly:  true,
		tproxyV6:      false,
		flushMangleV6: true,
		ipv6NAT:       true,
	})
	if !strings.Contains(flushedV6, "*mangle\n:PREROUTING ACCEPT [0:0]") ||
		strings.Contains(flushedV6, "TPROXY") ||
		strings.Contains(flushedV6, "--set-mark 0x1") ||
		strings.Contains(flushedV6, "--mark 0x1 -j ACCEPT") {
		t.Errorf("firewallRulesV6(flushMangleV6) unexpected rules:\n%s", flushedV6)
	}
}
