package egress

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"prison/internal/policy"
)

const (
	tunnelPort      = 8790
	udpTunnelPort   = 8791
	tproxyMark      = 1
	bypassMark      = 2
	sentinelNetwork = "127.99.0.0/16"
)

type firewallSpec struct {
	loopbackOnly  bool
	gateway       netip.Addr
	brokerPort    int
	gatewayPorts  []int
	tproxyV4      bool
	tproxyV6      bool
	flushMangleV4 bool
	flushMangleV6 bool
	ipv6NAT       bool
	ipPatterns    []policy.Pattern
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

func firewallRulesV4(spec firewallSpec) string {
	lines := firewallFilterV4(spec)
	lines = append(lines, firewallNATV4(spec)...)
	if spec.tproxyV4 {
		lines = append(lines, firewallMangleV4(spec)...)
	} else if spec.flushMangleV4 {
		lines = append(lines, firewallEmptyMangle()...)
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
	if spec.tproxyV4 {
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
	lines = append(lines, ipOutputRules(
		spec.ipPatterns, false, policy.ProtocolTCP, redirectAction)...)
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
	lines = append(lines, ipOutputRules(
		spec.ipPatterns, false, policy.ProtocolUDP, markAction)...)
	lines = append(lines, "COMMIT")
	return lines
}

func firewallRulesV6(spec firewallSpec) string {
	lines := firewallFilterV6(spec)
	if spec.ipv6NAT {
		lines = append(lines, firewallNATV6(spec)...)
	}
	if spec.tproxyV6 {
		lines = append(lines, firewallMangleV6(spec)...)
	} else if spec.flushMangleV6 {
		lines = append(lines, firewallEmptyMangle()...)
	}
	return strings.Join(lines, "\n") + "\n"
}

func firewallEmptyMangle() []string {
	return []string{
		"*mangle",
		":PREROUTING ACCEPT [0:0]",
		":INPUT ACCEPT [0:0]",
		":FORWARD ACCEPT [0:0]",
		":OUTPUT ACCEPT [0:0]",
		":POSTROUTING ACCEPT [0:0]",
		"COMMIT",
	}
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
	if spec.tproxyV6 {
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
	lines = append(lines, ipOutputRules(
		spec.ipPatterns, true, policy.ProtocolTCP, redirectAction)...)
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
	lines = append(lines, ipOutputRules(
		spec.ipPatterns, true, policy.ProtocolUDP, markAction)...)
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
