package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"prison/internal/hostfw"
	"prison/internal/ui"
)

func (a *app) addHostCommands(root *cobra.Command) {
	group := &cobra.Command{
		Use:   "host",
		Short: "set up this host for prison",
		Args:  cobra.NoArgs,
	}
	group.AddCommand(a.newHostFirewallCommand())
	a.addHostPlatformCommands(group)
	root.AddCommand(group)
}

func (a *app) newHostFirewallCommand() *cobra.Command {
	var removeRules bool
	command := &cobra.Command{
		Use:   "firewall",
		Short: "block box access to the host",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runHostFirewall(command, removeRules)
		},
	}
	command.Flags().BoolVar(&removeRules, "remove", false,
		"remove the rules")
	return command
}

func (a *app) runHostFirewall(command *cobra.Command, removeRules bool) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	console := environment.Console()
	inspection, err := environment.InspectHostFirewall(ctx)
	if err != nil {
		return err
	}
	if inspection.NotNeeded {
		console.Progress("no host firewall rules are needed " +
			"(boxes use virtio-vsock with no host network interface)")
		return nil
	}
	console.Progress("the rules are %s",
		hostFirewallStateText(inspection.State))
	if removeRules {
		if inspection.State == hostfw.StateMissing {
			console.Progress("the rules are not installed")
			return nil
		}
		if !console.Confirm("remove the rules with sudo?") {
			return ui.Exit(1, "canceled")
		}
		if err := environment.RemoveHostFirewall(ctx); err != nil {
			return err
		}
		console.Progress("done")
		return nil
	}

	out := console.OutWriter()
	printIndentedBlock(out, strings.Join(inspection.Description, "\n"))
	fmt.Fprintln(out)
	printIndentedBlock(out, inspection.Rules)
	fmt.Fprintln(out)
	if !console.Confirm("install these rules with sudo?") {
		return ui.Exit(1, "canceled")
	}
	return environment.InstallHostFirewall(ctx, inspection.Spec)
}

func hostFirewallStateText(state hostfw.State) string {
	switch state {
	case hostfw.StateInstalled:
		return "installed and loaded"
	case hostfw.StateStale:
		return "out of date or not loaded"
	case hostfw.StateMissing:
		return "not installed"
	default:
		return string(state)
	}
}

func printIndentedBlock(w io.Writer, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	fmt.Fprintln(w, ui.Indent(text, "  "))
}
