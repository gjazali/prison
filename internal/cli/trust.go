package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"prison/internal/config"
	"prison/internal/session"
	"prison/internal/ui"
)

func (a *app) addTrustCommand(root *cobra.Command) {
	var approveWithoutAsking bool
	command := &cobra.Command{
		Use:   "trust",
		Short: "approve this project's prison.toml",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runTrustCommand(command, approveWithoutAsking)
		},
	}
	command.Flags().BoolVar(&approveWithoutAsking, "yes", false,
		"approve without the confirmation prompt")
	root.AddCommand(command)
}

func (a *app) runTrustCommand(
	command *cobra.Command, approveWithoutAsking bool,
) error {
	currentSession, err := a.openSession(command, "")
	if err != nil {
		return err
	}
	console := currentSession.Console()
	if !currentSession.ConfigPresent {
		if currentSession.IsHostlessProject() {
			return fmt.Errorf("this box has no host directory for %s",
				session.ProjectConfigFileName)
		}
		return fmt.Errorf("there is no %s in %s",
			session.ProjectConfigFileName, currentSession.Directory)
	}
	if currentSession.ConfigTrusted {
		console.Progress("prison.toml is trusted")
		return nil
	}
	configurationContent := currentSession.ConfigContent
	projectConfiguration, err := config.LoadProject(
		currentSession.ConfigPath, configurationContent)
	if err != nil {
		return err
	}
	diffTool := resolveDiffTool(
		console, currentSession.Overrides, currentSession.Global)
	showConfigurationBeingTrusted(
		currentSession, configurationContent, diffTool)
	warnAboutWhatTheConfigurationGrants(console, projectConfiguration)
	if !approveWithoutAsking && !console.Confirm("trust this file?") {
		return ui.Exit(1, "not trusted")
	}
	ctx, cancel := commandContext()
	defer cancel()
	live, err := currentSession.TrustConfiguration(ctx, configurationContent)
	if err != nil {
		return err
	}
	reportTrustedConfiguration(console, live)
	return nil
}

func showConfigurationBeingTrusted(
	currentSession *session.Session,
	configurationContent []byte,
	diffTool string,
) {
	console := currentSession.Console()
	out := console.OutWriter()
	trustedCopyPath := currentSession.Project.TrustedConfigCopy()
	if _, err := os.Stat(trustedCopyPath); err != nil {
		console.Progress("prison.toml was never trusted:")
		if diffTool != "" {
			difference, diffErr := unifiedDifferenceWithLabels(
				os.DevNull, "/dev/null", session.ProjectConfigFileName,
				configurationContent)
			if diffErr == nil {
				err := pipeThroughConsole(
					console, diffTool, strings.NewReader(difference))
				if err == nil {
					fmt.Fprintln(out)
					return
				}
				console.Warn("%v", err)
			}
		}
		fmt.Fprintln(out, ui.Indent(string(configurationContent), "  "))
		return
	}
	difference, err := unifiedDifference(trustedCopyPath, configurationContent)
	if errors.Is(err, errNoDifference) {
		console.Progress("prison.toml did not change:")
		fmt.Fprintln(out, ui.Indent(string(configurationContent), "  "))
		return
	}
	console.Progress("prison.toml changed after it was trusted:")
	if err != nil {
		printBothConfigurations(console, trustedCopyPath, configurationContent)
		return
	}
	if diffTool != "" {
		err = pipeThroughConsole(
			console, diffTool, strings.NewReader(difference))
		if err == nil {
			fmt.Fprintln(out)
			return
		}
		console.Warn("%v", err)
	}
	fmt.Fprint(out, withoutFileHeader(difference))
	fmt.Fprintln(out)
}

func printBothConfigurations(
	console *ui.Console, trustedCopyPath string, configurationContent []byte,
) {
	out := console.OutWriter()
	trustedContent, err := os.ReadFile(trustedCopyPath)
	if err == nil {
		fmt.Fprintln(out, "trusted file:")
		fmt.Fprintln(out, ui.Indent(string(trustedContent), "  "))
	}
	fmt.Fprintln(out, "current file:")
	fmt.Fprintln(out, ui.Indent(string(configurationContent), "  "))
}

func warnAboutWhatTheConfigurationGrants(
	console *ui.Console, projectConfiguration *config.Project,
) {
	if len(projectConfiguration.Setup.Commands) > 0 {
		console.Warn("`[setup] commands` run in the box on the next `prison up`")
	}
	if projectConfiguration.Prison.Inmates != nil {
		console.Warn("`[prison] inmates` sets the tools in the box")
	}
	if hasConfiguredInmatePlugins(projectConfiguration.Inmates) {
		console.Warn(
			"`[inmates.*]` installs plugins in the box on the next `prison up`")
	}
	if len(projectConfiguration.MCP.Servers) > 0 {
		console.Warn(
			"`[[mcp.servers]]` configures MCP servers in the box " +
				"(commands run in the box; remote URLs extend egress)")
	}
	if len(projectConfiguration.Egress.Hosts) > 0 {
		console.Warn("`[egress] hosts` lets the box reach more hosts")
	}
	if projectConfiguration.Box.Sudo != nil && *projectConfiguration.Box.Sudo {
		console.Warn("`[box] sudo = true` gives root access in the box")
	}
}

func hasConfiguredInmatePlugins(
	inmates map[string]config.InmateConfig,
) bool {
	for _, entry := range inmates {
		if len(entry.Marketplaces) > 0 || len(entry.Plugins) > 0 {
			return true
		}
	}
	return false
}
