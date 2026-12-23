//go:build linux

package guest

import (
	"errors"
	"io"
	"log"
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
		tproxy:       true,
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
		tproxy:     true,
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
		tproxy:       true,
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

func TestFirewallSyncAllowListRetriesAndReplacesIncrementally(t *testing.T) {
	var commands []string
	applyCalls := 0
	failRoute := true
	manager := newFirewallManager(nil, log.New(io.Discard, "", 0), true,
		netip.Addr{}, 0, nil)
	manager.applyRules = func(_, _ string) error {
		applyCalls++
		return nil
	}
	manager.runCommand = func(name string, args ...string) (string, error) {
		line := name + " " + strings.Join(args, " ")
		commands = append(commands, line)
		if failRoute && strings.Contains(line, "route replace 10.0.0.0/24") {
			return "", errors.New("temporary netlink error")
		}
		return "", nil
	}

	firstPatterns, err := policy.ParseStrings([]string{
		"10.0.0.0/24:443",
		"192.0.2.10:443",
	})
	if err != nil {
		t.Fatal(err)
	}
	firstList := policy.NewAllowList(firstPatterns)

	manager.syncAllowList(firstList)
	if !manager.routesDirty {
		t.Fatal("routesDirty = false after route failure, want true")
	}

	failRoute = false
	commands = nil
	manager.syncAllowList(firstList)
	if manager.routesDirty {
		t.Fatal("routesDirty = true after retry succeeded, want false")
	}
	if applyCalls != 1 {
		t.Fatalf("applyRules calls = %d, want 1 during route-only retry",
			applyCalls)
	}
	if !slices.Contains(commands,
		"ip route replace 10.0.0.0/24 dev lo table 101") {
		t.Fatalf("retry did not install failed route: %v", commands)
	}

	secondPatterns, err := policy.ParseStrings([]string{
		"10.0.0.0/24:443",
		"198.51.100.0/24:443",
	})
	if err != nil {
		t.Fatal(err)
	}
	commands = nil
	manager.syncAllowList(policy.NewAllowList(secondPatterns))
	for _, cmd := range commands {
		if strings.Contains(cmd, "flush") {
			t.Fatalf("syncAllowList flushed routes instead of replacing: %v",
				commands)
		}
	}
	replaceIdx := slices.Index(commands,
		"ip route replace 198.51.100.0/24 dev lo table 101")
	delIdx := slices.Index(commands,
		"ip route del 192.0.2.10/32 dev lo table 101")
	if replaceIdx < 0 || delIdx < 0 || delIdx < replaceIdx {
		t.Fatalf("expected replace before delete, got %v", commands)
	}
}

func TestFirewallSyncAllowListClearsAfterPartialRouteFailure(t *testing.T) {
	var commands []string
	var lastV4 string
	manager := newFirewallManager(nil, log.New(io.Discard, "", 0), true,
		netip.Addr{}, 0, nil)
	manager.applyRules = func(v4, _ string) error {
		lastV4 = v4
		return nil
	}
	manager.runCommand = func(name string, args ...string) (string, error) {
		line := name + " " + strings.Join(args, " ")
		commands = append(commands, line)
		if strings.Contains(line, "route replace 10.0.0.0/24") {
			return "", errors.New("temporary netlink error")
		}
		return "", nil
	}

	patterns, err := policy.ParseStrings([]string{
		"10.0.0.0/24:443",
		"192.0.2.10:443",
	})
	if err != nil {
		t.Fatal(err)
	}
	manager.syncAllowList(policy.NewAllowList(patterns))

	commands = nil
	manager.syncAllowList(policy.NewAllowList(nil))
	if strings.Contains(lastV4, "192.0.2.10") ||
		strings.Contains(lastV4, "10.0.0.0/24") {
		t.Fatalf("stale IP rules remained after clearing allowlist:\n%s", lastV4)
	}
	if !slices.Contains(commands,
		"ip route del 192.0.2.10/32 dev lo table 101") {
		t.Fatalf("partially installed route was not deleted: %v", commands)
	}
	if manager.routesDirty || manager.lastIPKey != "" {
		t.Fatalf("state after clear = (key=%q, dirty=%v), want empty/false",
			manager.lastIPKey, manager.routesDirty)
	}
}
