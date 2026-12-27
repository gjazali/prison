//go:build linux

package egress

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

func TestFirewallSyncAllowListRetriesAndReplacesIncrementally(t *testing.T) {
	var commands []string
	applyCalls := 0
	failRoute := true
	manager := newFirewallManager(nil, log.New(io.Discard, "", 0), true,
		netip.Addr{}, 0, nil)
	manager.applyTable = func(program, _ string) error {
		if program == "iptables-restore" {
			applyCalls++
		}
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
			t.Fatalf("syncAllowList flushed routes: %v", commands)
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
	manager.applyTable = func(program, rules string) error {
		if program == "iptables-restore" {
			lastV4 = rules
		}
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

func assertEmptyMangleFlush(t *testing.T, label, rules string) {
	t.Helper()
	if !strings.Contains(rules, "*mangle\n:PREROUTING ACCEPT [0:0]") {
		t.Fatalf("%s did not flush *mangle:\n%s", label, rules)
	}
	for _, forbidden := range []string{
		"TPROXY",
		"--set-mark 0x1",
		"--mark 0x1 -j ACCEPT",
	} {
		if strings.Contains(rules, forbidden) {
			t.Fatalf("%s retained %q:\n%s", label, forbidden, rules)
		}
	}
}

func TestFirewallInstallInitialDisablesIPv6TProxyWhenV6RoutingFails(t *testing.T) {
	var appliedV4, appliedV6 []string
	var commands []string
	manager := newFirewallManager(nil, log.New(io.Discard, "", 0), true,
		netip.Addr{}, 0, nil)
	manager.applyTable = func(program, rules string) error {
		switch program {
		case "iptables-restore":
			appliedV4 = append(appliedV4, rules)
		case "ip6tables-restore":
			appliedV6 = append(appliedV6, rules)
		}
		return nil
	}
	manager.runCommand = func(name string, args ...string) (string, error) {
		line := name + " " + strings.Join(args, " ")
		commands = append(commands, line)
		if strings.Contains(line, "-6 route replace") {
			return "", errors.New("IPv6 policy routing disabled")
		}
		return "", nil
	}

	if err := manager.installInitial(); err != nil {
		t.Fatalf("installInitial() = %v", err)
	}
	v4Enabled, v6Enabled := manager.tproxyEnabled()
	if !v4Enabled || v6Enabled {
		t.Fatalf("tproxyEnabled() = (%v, %v), want (true, false)",
			v4Enabled, v6Enabled)
	}
	if len(appliedV4) != 1 || len(appliedV6) != 2 {
		t.Fatalf("apply counts = (v4=%d, v6=%d), want (1, 2)",
			len(appliedV4), len(appliedV6))
	}
	finalV4 := appliedV4[len(appliedV4)-1]
	finalV6 := appliedV6[len(appliedV6)-1]
	if !strings.Contains(finalV4, "TPROXY") ||
		!strings.Contains(finalV4, "--mark 0x1 -j ACCEPT") {
		t.Fatalf("final IPv4 rules lost TPROXY:\n%s", finalV4)
	}
	assertEmptyMangleFlush(t, "rollback IPv6 rules", finalV6)
	if !slices.Contains(commands,
		"ip -6 rule del fwmark 0x1 lookup 100") {
		t.Fatalf("IPv6 TPROXY rule was not cleaned up: %v", commands)
	}

	// Subsequent allowlist updates omit *mangle on IPv6 once flushed.
	patterns, err := policy.ParseStrings([]string{"[2001:db8::/32]:443/any"})
	if err != nil {
		t.Fatal(err)
	}
	manager.syncAllowList(policy.NewAllowList(patterns))
	afterSyncV6 := appliedV6[len(appliedV6)-1]
	if strings.Contains(afterSyncV6, "*mangle") {
		t.Fatalf("IPv6 rules after syncAllowList re-emitted *mangle:\n%s",
			afterSyncV6)
	}
}

func TestFirewallInstallInitialDisablesAllTProxyWhenV4RoutingFails(t *testing.T) {
	var finalV4, finalV6 string
	manager := newFirewallManager(nil, log.New(io.Discard, "", 0), true,
		netip.Addr{}, 0, nil)
	manager.applyTable = func(program, rules string) error {
		switch program {
		case "iptables-restore":
			finalV4 = rules
		case "ip6tables-restore":
			finalV6 = rules
		}
		return nil
	}
	manager.runCommand = func(name string, args ...string) (string, error) {
		line := name + " " + strings.Join(args, " ")
		if strings.Contains(line, "ip rule replace") {
			return "", errors.New("policy routing unsupported")
		}
		return "", nil
	}

	if err := manager.installInitial(); err != nil {
		t.Fatalf("installInitial() = %v", err)
	}
	v4Enabled, v6Enabled := manager.tproxyEnabled()
	if v4Enabled || v6Enabled {
		t.Fatalf("tproxyEnabled() = (%v, %v), want (false, false)",
			v4Enabled, v6Enabled)
	}
	assertEmptyMangleFlush(t, "rollback IPv4 rules", finalV4)
	assertEmptyMangleFlush(t, "rollback IPv6 rules", finalV6)
}

func TestFirewallInstallInitialKeepsIPv4TProxyWhenIPv6TProxyRestoreFails(t *testing.T) {
	var appliedV4, appliedV6 []string
	var commands []string
	manager := newFirewallManager(nil, log.New(io.Discard, "", 0), true,
		netip.Addr{}, 0, nil)
	manager.applyTable = func(program, rules string) error {
		if program == "ip6tables-restore" && strings.Contains(rules, "*mangle") {
			return errors.New("ip6table_mangle unavailable")
		}
		switch program {
		case "iptables-restore":
			appliedV4 = append(appliedV4, rules)
		case "ip6tables-restore":
			appliedV6 = append(appliedV6, rules)
		}
		return nil
	}
	manager.runCommand = func(name string, args ...string) (string, error) {
		commands = append(commands, name+" "+strings.Join(args, " "))
		return "", nil
	}

	if err := manager.installInitial(); err != nil {
		t.Fatalf("installInitial() = %v", err)
	}
	v4Enabled, v6Enabled := manager.tproxyEnabled()
	if !v4Enabled || v6Enabled {
		t.Fatalf("tproxyEnabled() = (%v, %v), want (true, false)",
			v4Enabled, v6Enabled)
	}
	if len(appliedV4) != 1 || !strings.Contains(appliedV4[0], "TPROXY") {
		t.Fatalf("IPv4 TPROXY was not preserved: %v", appliedV4)
	}
	if len(appliedV6) != 1 || strings.Contains(appliedV6[0], "*mangle") {
		t.Fatalf("IPv6 fallback rules unexpected: %v", appliedV6)
	}
	for _, cmd := range commands {
		if strings.Contains(cmd, "ip -6") {
			t.Fatalf("unexpected IPv6 TPROXY routing command: %v", commands)
		}
	}
}

func TestFirewallDisableTProxyV6FlushesMangleAndCleansRoutes(t *testing.T) {
	var appliedV4, appliedV6 []string
	var commands []string
	manager := newFirewallManager(nil, log.New(io.Discard, "", 0), true,
		netip.Addr{}, 0, nil)
	manager.applyTable = func(program, rules string) error {
		switch program {
		case "iptables-restore":
			appliedV4 = append(appliedV4, rules)
		case "ip6tables-restore":
			appliedV6 = append(appliedV6, rules)
		}
		return nil
	}
	manager.runCommand = func(name string, args ...string) (string, error) {
		commands = append(commands, name+" "+strings.Join(args, " "))
		return "", nil
	}

	if err := manager.installInitial(); err != nil {
		t.Fatalf("installInitial() = %v", err)
	}
	commands = nil
	if err := manager.disableTProxyV6(); err != nil {
		t.Fatalf("disableTProxyV6() = %v", err)
	}
	v4Enabled, v6Enabled := manager.tproxyEnabled()
	if !v4Enabled || v6Enabled {
		t.Fatalf("tproxyEnabled() = (%v, %v), want (true, false)",
			v4Enabled, v6Enabled)
	}
	if len(appliedV4) != 1 {
		t.Fatalf("IPv4 apply count = %d, want 1", len(appliedV4))
	}
	if len(appliedV6) != 2 {
		t.Fatalf("IPv6 apply count = %d, want 2", len(appliedV6))
	}
	assertEmptyMangleFlush(t, "disableTProxyV6 IPv6 rules", appliedV6[1])
	if !slices.Contains(commands, "ip -6 rule del fwmark 0x1 lookup 100") ||
		!slices.Contains(commands, "ip -6 route flush table 100") {
		t.Fatalf("IPv6 routing cleanup commands = %v", commands)
	}
}
