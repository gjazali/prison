package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"prison/internal/isolator"
	"prison/internal/plugin"
	"prison/internal/session"
	"prison/internal/ui"
	"prison/internal/vault"
)

func init() {
	registerGroup(addUpCommand)
	registerGroup(addSetupCommand)
}

func addUpCommand(root *cobra.Command) {
	var recreate bool
	var boxArgument string
	var ports []int
	var allowGlobalMCP bool
	command := &cobra.Command{
		Use:   "up",
		Short: "create or start this project's box",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runUp(boxArgument, session.UpOptions{
				Recreate:       recreate,
				Ports:          ports,
				AllowGlobalMCP: allowGlobalMCP,
			})
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	command.Flags().BoolVar(&recreate, "recreate", false,
		"replace an existing box while keeping its state")
	command.Flags().IntSliceVar(&ports, "port", nil,
		"publish a box port on host loopback (repeatable)")
	command.Flags().BoolVar(&allowGlobalMCP, "allow-global-mcp", false,
		"include global MCP servers in a cloned box")
	root.AddCommand(command)
}

func runUp(boxArgument string, options session.UpOptions) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := openSessionForBox(boxArgument)
	if err != nil {
		return err
	}
	result, err := current.Up(ctx, options)
	if err != nil {
		return err
	}
	printAccessSummary(ctx, current, result)
	return nil
}

func printAccessSummary(ctx context.Context, current *session.Session,
	result *session.UpResult) {
	fmt.Println()
	ui.Summary("box", "%s", current.BoxName)
	if current.Record != nil && current.Record.Box != nil && current.Record.Box.Sudo {
		ui.Summary("sudo", "granted in this box")
	}
	if result.Network.HostOnly {
		ui.Summary("network", "%s, host-only", result.Network.Name)
	} else {
		ui.Summary("network", "%s, not host-only", result.Network.Name)
	}
	if len(current.Inmates) > 0 {
		ui.Summary("inmates", "%s", describeInmates(current, result))
	}
	switch {
	case current.IsHostless():
		if current.Record != nil && current.Record.Source != "" {
			ui.Summary("source", "%s", current.Record.Source)
		}
		ui.Summary("workspace", "%s (isolated disk, %s)",
			session.WorkspaceDir, current.WorkspaceDiskSize())
	case current.IsClone():
		ui.Summary("project", "%s (cloned into %s, %s)",
			current.Directory, session.WorkspaceDir,
			current.WorkspaceDiskSize())
	default:
		ui.Summary("project", "%s -> %s", current.Directory, session.WorkspaceDir)
	}
	ui.Summary("state", "%s", current.Project.Dir)
	if len(result.Shadow) > 0 {
		ui.Summary("shadow", "%s", strings.Join(result.Shadow, ", "))
	}
	ui.Summary("image", "%s", result.Image)
	ui.Summary("egress", "%s", current.Project.EgressAllowFile())
	if box, err := current.Isolator.Box(ctx, current.BoxName); err == nil &&
		box.Address != "" {
		ui.Summary("ip", "%s", box.Address)
	}
	if current.ConfigPresent {
		if current.ConfigTrusted {
			ui.Summary("config", "prison.toml, trusted")
		} else {
			ui.Summary("config", "prison.toml, ignored until `prison trust`")
		}
	}
	for _, mapping := range result.Ports {
		printPortLine(mapping)
	}
	printSessionLines(current, result)
}

func printPortLine(mapping isolator.PortMapping) {
	if mapping.Host == mapping.Guest {
		ui.Summary("ports", "http://127.0.0.1:%d", mapping.Host)
		return
	}
	ui.Summary("ports", "http://127.0.0.1:%d -> %d", mapping.Host, mapping.Guest)
}

func describeInmates(current *session.Session, result *session.UpResult) string {
	profiles, _ := current.Project.InmateAuthProfiles()
	names := make([]string, 0, len(current.Inmates))
	for _, inmate := range current.Inmates {
		name := inmate.Name
		if inmate.Version != "" {
			name += ":" + inmate.Version
		}
		if profile := profiles[inmate.Name]; profile != "" && profile != vault.DefaultInmateProfile {
			name += " (" + profile + ")"
		}
		if !inmateIsInBox(inmate.Command.Run, result) {
			name += " (not in this box)"
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}

func inmateIsInBox(runCommand string, result *session.UpResult) bool {
	name := session.FirstWord(runCommand)
	return name != "" && result.Probe.Has(name)
}

func printSessionLines(current *session.Session, result *session.UpResult) {
	writeSessionLines(os.Stdout, current, result)
}

func writeSessionLines(w io.Writer, current *session.Session, result *session.UpResult) {
	fmt.Fprintln(w)
	boxFlag := ""
	if current.IsHostless() {
		target := ""
		if current.Project != nil {
			target = current.Project.Slug()
		}
		if target == "" {
			target = current.BoxName
		}
		if target != "" {
			boxFlag = " --box " + target
		}
	}
	var ready []*plugin.Inmate
	width := len("shell"+boxFlag) + 1
	if width < 8 {
		width = 8
	}
	for _, inmate := range current.Inmates {
		if !inmateIsInBox(inmate.Command.Run, result) {
			continue
		}
		ready = append(ready, inmate)
		if len(inmate.Name+boxFlag)+1 > width {
			width = len(inmate.Name+boxFlag) + 1
		}
	}
	for _, inmate := range ready {
		fmt.Fprintf(w, "  prison %-*s session with %s%s\n",
			width, inmate.Name+boxFlag, inmate.Name,
			formatSessionAliases(inmate.Inmate.Aliases, boxFlag))
	}
	fmt.Fprintf(w, "  prison %-*s interactive shell\n", width, "shell"+boxFlag)
}

func formatSessionAliases(aliases []string, boxFlag string) string {
	if len(aliases) == 0 {
		return ""
	}
	commands := make([]string, len(aliases))
	for index, alias := range aliases {
		commands[index] = "prison " + alias + boxFlag
	}
	label := "alias"
	if len(aliases) > 1 {
		label = "aliases"
	}
	return fmt.Sprintf(" (%s: %s)", label, strings.Join(commands, ", "))
}

func addSetupCommand(root *cobra.Command) {
	var force bool
	var boxArgument string
	command := &cobra.Command{
		Use:   "setup",
		Short: "install this project's dependencies in the box",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			ctx, cancel := commandContext()
			defer cancel()
			current, err := openSessionForBox(boxArgument)
			if err != nil {
				return err
			}
			if err := current.RequireRunning(ctx); err != nil {
				return err
			}
			if _, err := current.EnsureBrokerReady(ctx); err != nil {
				return err
			}
			current.WarnAboutUntrustedConfiguration()
			return current.RunSetup(ctx, force)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	command.Flags().BoolVar(&force, "force", false,
		"run the setup commands even if they did not change")
	root.AddCommand(command)
}
