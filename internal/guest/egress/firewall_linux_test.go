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
