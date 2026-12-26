package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/plugin"
	"prison/internal/session"
	"prison/internal/state"
	"prison/internal/ui"
	"prison/internal/vault"
)

func init() {
	registerGroup(addUpCommand)
	registerGroup(addSetupCommand)
}

type upCommandOptions struct {
	BoxArgument       string
	RawSource         string
	Recreate          bool
	Ports             []int
	AllowGlobalMCP    bool
	Clone             bool
	Empty             bool
	Name              string
	Disk              string
	Extract           bool
	Unwrap            bool
	ForceDownload     bool
	RecurseSubmodules bool
}

func addUpCommand(root *cobra.Command) {
	var options upCommandOptions
	command := &cobra.Command{
		Use:   "up [source]",
		Short: "create or start a box for this project or a source",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			opts := options
			if len(arguments) == 1 {
				opts.RawSource = arguments[0]
			}
			return runUp(command, opts)
		},
	}
	command.Flags().StringVar(&options.BoxArgument, "box", "",
		"target box name, slug, or project id")
	command.Flags().BoolVar(&options.Recreate, "recreate", false,
		"replace an existing box while keeping its state")
	command.Flags().IntSliceVar(&options.Ports, "port", nil,
		"publish a box port on host loopback (repeatable)")
	command.Flags().BoolVar(&options.AllowGlobalMCP, "allow-global-mcp", false,
		"include global MCP servers in hostless mode")
	command.Flags().BoolVar(&options.Clone, "clone", false,
		"copy this project directory into an isolated box disk")
	command.Flags().BoolVar(&options.Empty, "empty", false,
		"create an isolated box with an empty workspace")
	command.Flags().StringVar(&options.Name, "name", "",
		"slug name for a new box from a source or `--empty`")
	command.Flags().StringVar(&options.Disk, "disk", "",
		"workspace disk size for an isolated box (for example `64G`)")
	command.Flags().BoolVar(&options.Extract, "extract", false,
		"extract downloaded or local archives into the workspace")
	command.Flags().BoolVar(&options.Unwrap, "unwrap", false,
		"extract an archive and unwrap a single top-level directory")
	command.Flags().BoolVar(&options.ForceDownload, "download", false,
		"treat a URL as a file download")
	command.Flags().BoolVar(&options.RecurseSubmodules, "recurse-submodules",
		false, "clone Git submodules from a Git URL")
	root.AddCommand(command)
}

func validateUpCommandOptions(options upCommandOptions) error {
	if strings.TrimSpace(options.BoxArgument) != "" {
		if strings.TrimSpace(options.RawSource) != "" {
			return errors.New("cannot combine `--box` with a source argument")
		}
		if options.Empty {
			return errors.New("cannot combine `--box` with `--empty`")
		}
		if strings.TrimSpace(options.Name) != "" {
			return errors.New("cannot combine `--box` with `--name`")
		}
	}
	if options.Recreate {
		if strings.TrimSpace(options.RawSource) != "" {
			return errors.New(
				"cannot combine `--recreate` with a source argument")
		}
		if options.Empty {
			return errors.New("cannot combine `--recreate` with `--empty`")
		}
	}
	if options.Disk != "" {
		if err := config.ValidateDiskSize("--disk", options.Disk); err != nil {
			return err
		}
	}
	for _, port := range options.Ports {
		if err := config.ValidatePort("--port", port); err != nil {
			return err
		}
	}
	return nil
}

func runUp(command *cobra.Command, options upCommandOptions) error {
	if err := validateUpCommandOptions(options); err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()

	sourceSpec, err := session.PrepareSource(ctx, session.SourcePrepareOptions{
		RawSource:         options.RawSource,
		Empty:             options.Empty,
		Clone:             options.Clone,
		Name:              options.Name,
		Extract:           options.Extract,
		Unwrap:            options.Unwrap,
		ForceDownload:     options.ForceDownload,
		RecurseSubmodules: options.RecurseSubmodules,
		AllowLoopback:     brokerAllowLoopbackEgress(),
	})
	if err != nil {
		return err
	}

	environment, err := loadEnvironmentFor(command)
	if err != nil {
		return err
	}

	var current *session.Session
	createdNewHostless := false
	if sourceSpec != nil {
		current, err = environment.NewHostlessSession(sourceSpec)
		if err != nil {
			return err
		}
		createdNewHostless = true
	} else {
		current, err = environment.OpenTarget(options.BoxArgument)
		if err != nil {
			return err
		}
	}

	upOptions := session.UpOptions{
		Recreate:       options.Recreate,
		Ports:          options.Ports,
		AllowGlobalMCP: options.AllowGlobalMCP,
		Disk:           options.Disk,
		Source:         sourceSpec,
	}
	if options.Clone {
		upOptions.WorkspaceMode = state.WorkspaceModeHostless
	}

	result, err := current.Up(ctx, upOptions)
	if err != nil {
		if createdNewHostless {
			current.CleanupFailedBox(ctx)
		}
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
	case current.IsHostlessProject():
		if current.Record != nil && current.Record.Source != "" {
			ui.Summary("source", "%s", current.Record.Source)
		}
		ui.Summary("workspace", "%s (isolated disk, %s)",
			session.WorkspaceDir, current.WorkspaceDiskSize())
	case current.IsHostlessMode():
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
		box.Transport.Kind == isolator.TransportTCP &&
		box.Transport.Address != "" {
		ui.Summary("ip", "%s", box.Transport.Address)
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
	if current.IsHostlessProject() {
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
