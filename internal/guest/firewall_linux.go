//go:build linux

package guest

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

	"prison/internal/policy"
)

const sentinelNetwork = "127.99.0.0/16"

const egressProbeTimeout = 3 * time.Second

type firewallSpec struct {
	loopbackOnly bool
	gateway      netip.Addr
	brokerPort   int
	gatewayPorts []int
	tproxy       bool
	ipv6NAT      bool
	ipPatterns   []policy.Pattern
}

type firewallManager struct {
	mutex          sync.Mutex
	runner         *commandRunner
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

func newFirewallManager(runner *commandRunner, logger *log.Logger,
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
	return m.runner.run(name, arguments...)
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

func setupTProxyRouting(runner *commandRunner, logger *log.Logger) error {
	markText := formatHexMark(tproxyMark)
	tableText := strconv.Itoa(tproxyRouteTable)
	prioText := strconv.Itoa(tproxyRulePriority)

	v4Commands := [][]string{
		{"ip", "rule", "replace", "fwmark", markText, "lookup", tableText, "pref", prioText},
		{"ip", "route", "replace", "local", "0.0.0.0/0", "dev", "lo", "table", tableText},
	}
	for _, cmd := range v4Commands {
		if _, err := runner.run(cmd[0], cmd[1:]...); err != nil {
			return err
		}
	}
	v6Commands := [][]string{
		{"ip", "-6", "rule", "replace", "fwmark", markText, "lookup", tableText, "pref", prioText},
		{"ip", "-6", "route", "replace", "local", "::/0", "dev", "lo", "table", tableText},
	}
	for _, cmd := range v6Commands {
		if _, err := runner.run(cmd[0], cmd[1:]...); err != nil {
			logger.Printf("firewall: IPv6 TPROXY routing is unavailable: %v", err)
			break
		}
	}
	return nil
}

func cleanupTProxyRouting(runner *commandRunner) {
	markText := formatHexMark(tproxyMark)
	tableText := strconv.Itoa(tproxyRouteTable)
	_, _ = runner.run("ip", "rule", "del", "fwmark", markText, "lookup", tableText)
	_, _ = runner.run("ip", "route", "flush", "table", tableText)
	_, _ = runner.run("ip", "-6", "rule", "del", "fwmark", markText, "lookup", tableText)
	_, _ = runner.run("ip", "-6", "route", "flush", "table", tableText)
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

func extractIPPatterns(list *policy.AllowList) []policy.Pattern {
	var result []policy.Pattern
	for _, pattern := range list.Patterns() {
		if pattern.IsIP() {
			result = append(result, pattern)
		}
	}
	return result
}

func ipPatternsFingerprint(patterns []policy.Pattern) string {
	if len(patterns) == 0 {
		return ""
	}
	parts := make([]string, len(patterns))
	for i, pattern := range patterns {
		parts[i] = pattern.String()
	}
	slices.Sort(parts)
	return strings.Join(parts, "\n")
}

func collectRoutePrefixes(patterns []policy.Pattern) (v4, v6 []netip.Prefix) {
	seenV4 := map[netip.Prefix]bool{}
	seenV6 := map[netip.Prefix]bool{}
	for _, pattern := range patterns {
		if !pattern.IsIP() {
			continue
		}
		prefix := pattern.Prefix.Masked()
		if prefix.Addr().Is4() {
			if !seenV4[prefix] {
				seenV4[prefix] = true
				v4 = append(v4, prefix)
			}
		} else if prefix.Addr().Is6() {
			if !seenV6[prefix] {
				seenV6[prefix] = true
				v6 = append(v6, prefix)
			}
		}
	}
	return v4, v6
}

func defaultGateway(runner *commandRunner) (netip.Addr, error) {
	if output, err := runner.run("ip", "route", "show", "default"); err == nil {
		if address, ok := parseIPRouteDefault(output); ok {
			return address, nil
		}
	}
	content, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return netip.Addr{}, err
	}
	return parseProcNetRoute(string(content))
}

func applyFirewallRules(runner *commandRunner, v4, v6 string) error {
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
func applyFirewallTable(runner *commandRunner, program, rules string) error {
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
	_, err = runner.run(program, path)
	return err
}

func firewallRulesV4(spec firewallSpec) string {
	lines := firewallFilterV4(spec)
	lines = append(lines, firewallNATV4(spec)...)
	if spec.tproxy {
		lines = append(lines, firewallMangleV4(spec)...)
	}
	return strings.Join(lines, "\n") + "\n"
}

func firewallFilterV4(spec firewallSpec) []string {
	lines := []string{
		"*filter",
		":INPUT DROP [0:0]",
		":FORWARD DROP [0:0]",
		":OUTPUT DROP [0:0]",
		"-A INPUT -i lo -j ACCEPT",
		"-A OUTPUT -o lo -d 127.0.0.0/8 -j ACCEPT",
		"-A INPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
		"-A OUTPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
		"-A OUTPUT -m mark --mark " + formatHexMark(bypassMark) + " -j ACCEPT",
	}
	if spec.tproxy {
		lines = append(lines,
			"-A OUTPUT -m mark --mark "+formatHexMark(tproxyMark)+" -j ACCEPT")
	}
	if !spec.loopbackOnly {
		gatewayText := spec.gateway.String()
		lines = append(lines,
			"-A INPUT -s "+gatewayText+" -j ACCEPT",
			"-A OUTPUT -d "+gatewayText+" -p udp --dport 67 -j ACCEPT",
			"-A OUTPUT -d "+gatewayText+" -p tcp --dport "+
				strconv.Itoa(spec.brokerPort)+" -j ACCEPT",
		)
		for _, port := range spec.gatewayPorts {
			lines = append(lines, "-A OUTPUT -d "+gatewayText+
				" -p tcp --dport "+strconv.Itoa(port)+" -j ACCEPT")
		}
	}
	lines = append(lines,
		"-A OUTPUT -p tcp -j REJECT --reject-with tcp-reset",
		"-A OUTPUT -j REJECT --reject-with icmp-port-unreachable",
		"COMMIT",
	)
	return lines
}

func firewallNATV4(spec firewallSpec) []string {
	lines := []string{
		"*nat",
		":PREROUTING ACCEPT [0:0]",
		":INPUT ACCEPT [0:0]",
		":OUTPUT ACCEPT [0:0]",
		":POSTROUTING ACCEPT [0:0]",
		"-A OUTPUT -m mark --mark " + formatHexMark(bypassMark) + " -j RETURN",
	}
	if !spec.loopbackOnly {
		gatewayText := spec.gateway.String()
		lines = append(lines, "-A OUTPUT -d "+gatewayText+
			" -p tcp --dport "+strconv.Itoa(spec.brokerPort)+" -j RETURN")
		for _, port := range spec.gatewayPorts {
			lines = append(lines, "-A OUTPUT -d "+gatewayText+
				" -p tcp --dport "+strconv.Itoa(port)+" -j RETURN")
		}
	}
	redirectAction := "-j REDIRECT --to-ports " + strconv.Itoa(tunnelPort)
	lines = append(lines,
		"-A OUTPUT -d "+sentinelNetwork+" -p tcp "+redirectAction,
		"-A OUTPUT -d 127.0.0.0/8 -j RETURN",
	)
	lines = append(lines, ipOutputRules(spec.ipPatterns, false, policy.ProtocolTCP, redirectAction)...)
	lines = append(lines, "COMMIT")
	return lines
}

func firewallMangleV4(spec firewallSpec) []string {
	tproxyMarkText := formatHexMark(tproxyMark)
	markAction := "-j MARK --set-mark " + tproxyMarkText
	lines := []string{
		"*mangle",
		":PREROUTING ACCEPT [0:0]",
		":INPUT ACCEPT [0:0]",
		":FORWARD ACCEPT [0:0]",
		":OUTPUT ACCEPT [0:0]",
		":POSTROUTING ACCEPT [0:0]",
		"-A PREROUTING -i lo -p udp -m mark --mark " + tproxyMarkText +
			" -j TPROXY --on-port " + strconv.Itoa(udpTunnelPort) +
			" --on-ip 127.0.0.1 --tproxy-mark " + tproxyMarkText,
		"-A OUTPUT -m mark --mark " + formatHexMark(bypassMark) + " -j RETURN",
	}
	if !spec.loopbackOnly {
		lines = append(lines,
			"-A OUTPUT -d "+spec.gateway.String()+" -p udp --dport 67 -j RETURN")
	}
	lines = append(lines,
		"-A OUTPUT -d "+sentinelNetwork+" -p udp "+markAction,
		"-A OUTPUT -d 127.0.0.0/8 -j RETURN",
	)
	lines = append(lines, ipOutputRules(spec.ipPatterns, false, policy.ProtocolUDP, markAction)...)
	lines = append(lines, "COMMIT")
	return lines
}

func firewallRulesV6(spec firewallSpec) string {
	lines := firewallFilterV6(spec)
	if spec.ipv6NAT {
		lines = append(lines, firewallNATV6(spec)...)
	}
	if spec.tproxy {
		lines = append(lines, firewallMangleV6(spec)...)
	}
	return strings.Join(lines, "\n") + "\n"
}

func firewallFilterV6(spec firewallSpec) []string {
	lines := []string{
		"*filter",
		":INPUT DROP [0:0]",
		":FORWARD DROP [0:0]",
		":OUTPUT DROP [0:0]",
		"-A INPUT -i lo -j ACCEPT",
		"-A OUTPUT -o lo -d ::1/128 -j ACCEPT",
		"-A INPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
		"-A OUTPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
		"-A OUTPUT -m mark --mark " + formatHexMark(bypassMark) + " -j ACCEPT",
	}
	if spec.tproxy {
		lines = append(lines,
			"-A OUTPUT -m mark --mark "+formatHexMark(tproxyMark)+" -j ACCEPT")
	}
	if !spec.loopbackOnly {
		lines = append(lines,
			"-A INPUT -p ipv6-icmp -j ACCEPT",
			"-A OUTPUT -p ipv6-icmp -j ACCEPT",
		)
	}
	lines = append(lines,
		"-A OUTPUT -p tcp -j REJECT --reject-with tcp-reset",
		"-A OUTPUT -j REJECT --reject-with icmp6-port-unreachable",
		"COMMIT",
	)
	return lines
}

func firewallNATV6(spec firewallSpec) []string {
	redirectAction := "-j REDIRECT --to-ports " + strconv.Itoa(tunnelPort)
	lines := []string{
		"*nat",
		":PREROUTING ACCEPT [0:0]",
		":INPUT ACCEPT [0:0]",
		":OUTPUT ACCEPT [0:0]",
		":POSTROUTING ACCEPT [0:0]",
		"-A OUTPUT -m mark --mark " + formatHexMark(bypassMark) + " -j RETURN",
		"-A OUTPUT -d ::1/128 -j RETURN",
	}
	lines = append(lines, ipOutputRules(spec.ipPatterns, true, policy.ProtocolTCP, redirectAction)...)
	lines = append(lines, "COMMIT")
	return lines
}

func firewallMangleV6(spec firewallSpec) []string {
	tproxyMarkText := formatHexMark(tproxyMark)
	markAction := "-j MARK --set-mark " + tproxyMarkText
	lines := []string{
		"*mangle",
		":PREROUTING ACCEPT [0:0]",
		":INPUT ACCEPT [0:0]",
		":FORWARD ACCEPT [0:0]",
		":OUTPUT ACCEPT [0:0]",
		":POSTROUTING ACCEPT [0:0]",
		"-A PREROUTING -i lo -p udp -m mark --mark " + tproxyMarkText +
			" -j TPROXY --on-port " + strconv.Itoa(udpTunnelPort) +
			" --on-ip ::1 --tproxy-mark " + tproxyMarkText,
		"-A OUTPUT -m mark --mark " + formatHexMark(bypassMark) + " -j RETURN",
		"-A OUTPUT -d ::1/128 -j RETURN",
	}
	lines = append(lines, ipOutputRules(spec.ipPatterns, true, policy.ProtocolUDP, markAction)...)
	lines = append(lines, "COMMIT")
	return lines
}

func ipOutputRules(patterns []policy.Pattern, ipv6 bool, proto policy.Protocol,
	action string) []string {
	var lines []string
	protoName := string(proto)
	for _, pattern := range patterns {
		if !pattern.IsIP() || pattern.Prefix.Addr().Is6() != ipv6 ||
			!pattern.MatchesProtocol(proto) {
			continue
		}
		prefix := pattern.Prefix.Masked().String()
		if pattern.AllPorts {
			lines = append(lines, "-A OUTPUT -d "+prefix+" -p "+protoName+" "+action)
			continue
		}
		for _, port := range pattern.Ports {
			lines = append(lines, "-A OUTPUT -d "+prefix+" -p "+protoName+
				" --dport "+strconv.Itoa(port)+" "+action)
		}
	}
	return lines
}

func formatHexMark(mark int) string {
	return fmt.Sprintf("0x%x", mark)
}

func proveEgressClosed() error {
	conn, err := net.DialTimeout("tcp4", "1.1.1.1:443", egressProbeTimeout)
	if err != nil {
		return nil
	}
	conn.Close()
	return fmt.Errorf("egress is open after the firewall rules are applied")
}
