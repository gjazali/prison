//go:build linux

package egress

import (
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"prison/internal/guest/procrun"
	"prison/internal/policy"
)

const (
	tproxyRouteTable    = 100
	ipRouteTable        = 101
	tproxyRulePriority  = 1000
	ipRouteRulePriority = 32768
	egressProbeTimeout  = 3 * time.Second
)

type firewallManager struct {
	mutex          sync.Mutex
	runner         *procrun.Runner
	runCommand     func(name string, arguments ...string) (string, error)
	applyRules     func(v4, v6 string) error
	logger         *log.Logger
	spec           firewallSpec
	lastIPKey      string
	routesDirty    bool
	ipRoutesActive bool
	v4Routes       map[netip.Prefix]bool
	v6Routes       map[netip.Prefix]bool
}

func newFirewallManager(runner *procrun.Runner, logger *log.Logger,
	loopbackOnly bool, gateway netip.Addr, brokerPort int,
	gatewayPorts []int) *firewallManager {
	return &firewallManager{
		runner: runner,
		logger: logger,
		spec: firewallSpec{
			loopbackOnly: loopbackOnly,
			gateway:      gateway,
			brokerPort:   brokerPort,
			gatewayPorts: append([]int(nil), gatewayPorts...),
			tproxy:       true,
			ipv6NAT:      true,
		},
	}
}

func (m *firewallManager) installInitial() error {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	if err := m.applyCurrentLocked(); err == nil {
		if err := setupTProxyRouting(m.runner, m.logger); err != nil {
			cleanupTProxyRouting(m.runner)
			m.logger.Printf("firewall: cannot set up TPROXY routes (%v). "+
				"Using TCP-only egress", err)
			m.spec.tproxy = false
			return m.applyCurrentLocked()
		}
		return nil
	}

	// Older guest kernels lack TPROXY or IPv6 NAT support.
	m.spec.tproxy = false
	if err := m.applyCurrentLocked(); err == nil {
		m.logger.Printf("firewall: the kernel has no TPROXY support. " +
			"Rebuild the guest kernel with `make kernel` for UDP egress")
		return nil
	}

	m.spec.ipv6NAT = false
	if err := m.applyCurrentLocked(); err != nil {
		return err
	}
	m.logger.Printf("firewall: the kernel has no TPROXY or IPv6 NAT support. " +
		"Rebuild the guest kernel with `make kernel`")
	return nil
}

func (m *firewallManager) tproxyEnabled() bool {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	return m.spec.tproxy
}

func (m *firewallManager) syncAllowList(list *policy.AllowList) {
	if list == nil {
		return
	}
	ipPatterns := extractIPPatterns(list)
	key := ipPatternsFingerprint(ipPatterns)

	m.mutex.Lock()
	defer m.mutex.Unlock()
	if key == m.lastIPKey && !m.routesDirty {
		return
	}
	if key != m.lastIPKey {
		previous := m.spec.ipPatterns
		m.spec.ipPatterns = ipPatterns
		if err := m.applyCurrentLocked(); err != nil {
			m.spec.ipPatterns = previous
			m.logger.Printf("firewall: cannot update IP and CIDR rules: %v", err)
			return
		}
		m.lastIPKey = key
		m.routesDirty = true
	}
	if err := m.syncIPRoutesLocked(ipPatterns); err != nil {
		m.logger.Printf("firewall: cannot update IP and CIDR routes: %v", err)
		return
	}
	m.routesDirty = false
}

func (m *firewallManager) run(name string, arguments ...string) (string, error) {
	if m.runCommand != nil {
		return m.runCommand(name, arguments...)
	}
	return m.runner.Run(name, arguments...)
}

func (m *firewallManager) applyCurrentLocked() error {
	v4 := firewallRulesV4(m.spec)
	v6 := firewallRulesV6(m.spec)
	if m.applyRules != nil {
		return m.applyRules(v4, v6)
	}
	return applyFirewallRules(m.runner, v4, v6)
}

func (m *firewallManager) syncIPRoutesLocked(patterns []policy.Pattern) error {
	v4Prefixes, v6Prefixes := collectRoutePrefixes(patterns)
	if len(v4Prefixes) == 0 && len(v6Prefixes) == 0 && !m.ipRoutesActive {
		return nil
	}
	if !m.ipRoutesActive {
		if err := ensureIPRouteRules(m.run, m.logger); err != nil {
			return err
		}
		m.ipRoutesActive = true
	}
	if m.v4Routes == nil {
		m.v4Routes = map[netip.Prefix]bool{}
	}
	if m.v6Routes == nil {
		m.v6Routes = map[netip.Prefix]bool{}
	}
	tableText := strconv.Itoa(ipRouteTable)
	firstErr := syncLoopbackRouteFamily(m.run, false, tableText,
		m.v4Routes, v4Prefixes)
	if err := syncLoopbackRouteFamily(m.run, true, tableText,
		m.v6Routes, v6Prefixes); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// syncLoopbackRouteFamily installs desired routes before deleting obsolete
// ones so retained prefixes stay routed during updates.
func syncLoopbackRouteFamily(
	run func(name string, arguments ...string) (string, error),
	ipv6 bool,
	table string,
	installed map[netip.Prefix]bool,
	desired []netip.Prefix,
) error {
	var firstErr error
	wanted := make(map[netip.Prefix]bool, len(desired))
	for _, prefix := range desired {
		wanted[prefix] = true
		args := []string{"route", "replace", prefix.String(), "dev", "lo",
			"table", table}
		if ipv6 {
			args = append([]string{"-6"}, args...)
		}
		if _, err := run("ip", args...); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		installed[prefix] = true
	}
	var obsolete []netip.Prefix
	for prefix := range installed {
		if !wanted[prefix] {
			obsolete = append(obsolete, prefix)
		}
	}
	slices.SortFunc(obsolete, func(a, b netip.Prefix) int {
		return strings.Compare(a.String(), b.String())
	})
	for _, prefix := range obsolete {
		args := []string{"route", "del", prefix.String(), "dev", "lo",
			"table", table}
		if ipv6 {
			args = append([]string{"-6"}, args...)
		}
		output, err := run("ip", args...)
		if err != nil && !strings.Contains(output, "No such process") {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		delete(installed, prefix)
	}
	return firstErr
}

func setupTProxyRouting(runner *procrun.Runner, logger *log.Logger) error {
	markText := formatHexMark(tproxyMark)
	tableText := strconv.Itoa(tproxyRouteTable)
	prioText := strconv.Itoa(tproxyRulePriority)

	v4Commands := [][]string{
		{"ip", "rule", "replace", "fwmark", markText, "lookup", tableText, "pref", prioText},
		{"ip", "route", "replace", "local", "0.0.0.0/0", "dev", "lo", "table", tableText},
	}
	for _, cmd := range v4Commands {
		if _, err := runner.Run(cmd[0], cmd[1:]...); err != nil {
			return err
		}
	}
	v6Commands := [][]string{
		{"ip", "-6", "rule", "replace", "fwmark", markText, "lookup", tableText, "pref", prioText},
		{"ip", "-6", "route", "replace", "local", "::/0", "dev", "lo", "table", tableText},
	}
	for _, cmd := range v6Commands {
		if _, err := runner.Run(cmd[0], cmd[1:]...); err != nil {
			logger.Printf("firewall: IPv6 TPROXY routing is unavailable: %v", err)
			break
		}
	}
	return nil
}

func cleanupTProxyRouting(runner *procrun.Runner) {
	markText := formatHexMark(tproxyMark)
	tableText := strconv.Itoa(tproxyRouteTable)
	_, _ = runner.Run("ip", "rule", "del", "fwmark", markText, "lookup", tableText)
	_, _ = runner.Run("ip", "route", "flush", "table", tableText)
	_, _ = runner.Run("ip", "-6", "rule", "del", "fwmark", markText, "lookup", tableText)
	_, _ = runner.Run("ip", "-6", "route", "flush", "table", tableText)
}

func ensureIPRouteRules(
	run func(name string, arguments ...string) (string, error),
	logger *log.Logger,
) error {
	tableText := strconv.Itoa(ipRouteTable)
	prioText := strconv.Itoa(ipRouteRulePriority)
	if _, err := run("ip", "rule", "replace", "lookup", tableText, "pref", prioText); err != nil {
		return err
	}
	if _, err := run("ip", "-6", "rule", "replace", "lookup", tableText, "pref", prioText); err != nil {
		logger.Printf("firewall: IPv6 fallback routing is unavailable: %v", err)
	}
	return nil
}

func applyFirewallRules(runner *procrun.Runner, v4, v6 string) error {
	restores := []struct{ program, rules string }{
		{"iptables-restore", v4},
		{"ip6tables-restore", v6},
	}
	for _, restore := range restores {
		if err := applyFirewallTable(
			runner, restore.program, restore.rules); err != nil {
			return err
		}
	}
	return nil
}

// applyFirewallTable writes rules to a temporary file and loads them with
// `iptables-restore` so each table replaces in one step.
func applyFirewallTable(runner *procrun.Runner, program, rules string) error {
	file, err := os.CreateTemp("/run", "prison-firewall-*")
	if err != nil {
		return err
	}
	path := file.Name()
	defer os.Remove(path)
	if _, err := file.WriteString(rules); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	_, err = runner.Run(program, path)
	return err
}

func proveEgressClosed() error {
	conn, err := net.DialTimeout("tcp4", "1.1.1.1:443", egressProbeTimeout)
	if err != nil {
		return nil
	}
	conn.Close()
	return fmt.Errorf("egress is open after the firewall rules are applied")
}
