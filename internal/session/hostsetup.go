package session

import (
	"context"
	"fmt"
	"runtime"
	"strings"

	"prison/internal/hostfw"
	"prison/internal/isolator"
	"prison/internal/ui"
)

type HostFirewallInspection struct {
	NotNeeded   bool
	Spec        hostfw.Spec
	State       hostfw.State
	Description []string
	Rules       string
}

func (e *Environment) HostFirewallSpec(
	network isolator.NetworkInfo) hostfw.Spec {
	return hostfw.Spec{
		SubnetV4:   network.SubnetV4,
		BrokerPort: e.Overrides.BrokerPort,
	}
}

func (e *Environment) InspectHostFirewall(
	ctx context.Context,
) (*HostFirewallInspection, error) {
	if err := e.Isolator.Require(ctx); err != nil {
		return nil, err
	}
	network, err := e.Isolator.Network(ctx, e.Overrides.Network)
	if err != nil {
		return nil, err
	}
	if !network.RequiresHostFirewall {
		return &HostFirewallInspection{NotNeeded: true}, nil
	}
	if network.SubnetV4 == "" {
		return nil, fmt.Errorf("cannot read the subnet of the %s network. "+
			"Run `prison up`", e.Overrides.Network)
	}
	spec := e.HostFirewallSpec(network)
	state, err := hostfw.Status(ctx, spec, hostfw.SystemRunner)
	if err != nil {
		return nil, err
	}
	if state == hostfw.StateUnsupported {
		return nil, fmt.Errorf("the firewall is not supported on %s",
			runtime.GOOS)
	}
	return &HostFirewallInspection{
		Spec:        spec,
		State:       state,
		Description: hostfw.Describe(),
		Rules:       hostfw.Rules(spec),
	}, nil
}

func (e *Environment) InstallHostFirewall(
	ctx context.Context, spec hostfw.Spec,
) error {
	return hostfw.Install(ctx, spec, e.Root.Path, hostfw.SystemRunner)
}

func (e *Environment) RemoveHostFirewall(ctx context.Context) error {
	return hostfw.Remove(ctx, hostfw.SystemRunner)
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
