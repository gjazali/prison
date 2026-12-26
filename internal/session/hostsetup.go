package session

import (
	"context"
	"fmt"
	"strings"

	"prison/internal/hostfw"
	"prison/internal/isolator"
	"prison/internal/ui"
)

func (e *Environment) HostFirewallSpec(
	network isolator.NetworkInfo) hostfw.Spec {
	return hostfw.Spec{
		SubnetV4:   network.SubnetV4,
		BrokerPort: e.Overrides.BrokerPort,
	}
}

func (s *Session) hostFirewallIsMissing(
	ctx context.Context, network isolator.NetworkInfo) bool {
	if !network.RequiresHostFirewall {
		return false
	}
	firewallState, err := hostfw.Status(ctx,
		s.HostFirewallSpec(network), hostfw.SystemRunner)
	if err != nil {
		return true
	}
	return firewallState != hostfw.StateInstalled &&
		firewallState != hostfw.StateUnsupported
}

func (s *Session) ensureHostFirewall(
	ctx context.Context, network isolator.NetworkInfo) error {
	if !s.hostFirewallIsMissing(ctx, network) {
		return nil
	}
	spec := s.HostFirewallSpec(network)
	console := s.Console()
	errWriter := console.ErrWriter()
	console.Progress("installing the host packet filter rules")
	if lines := hostfw.Describe(); len(lines) > 0 {
		fmt.Fprintln(errWriter, ui.Indent(strings.Join(lines, "\n"), "    "))
	}
	if rules := hostfw.Rules(spec); rules != "" {
		fmt.Fprintln(errWriter, ui.Indent(rules, "    "))
	}
	err := hostfw.Install(
		ctx, spec, s.Root.Path, hostfw.SystemRunner)
	if err != nil {
		return fmt.Errorf("cannot install the host packet filter rules: %w. "+
			"Run `prison host firewall`", err)
	}
	return nil
}
