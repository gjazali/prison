package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"prison/internal/atomicfile"
	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/session"
	"prison/internal/state"
	"prison/internal/textdiff"
	"prison/internal/ui"
)

const trustedConfigCopyMode = 0o600

const (
	trustedConfigLabel = "prison.toml (trusted)"
	currentConfigLabel = "prison.toml (now)"
)

var errNoDifference = errors.New("the files are the same")

func init() {
	registerGroup(addTrustCommand)
}

func addTrustCommand(root *cobra.Command) {
	var approveWithoutAsking bool
	command := &cobra.Command{
		Use:   "trust",
		Short: "approve this project's prison.toml",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runTrustCommand(command, approveWithoutAsking)
		},
	}
	command.Flags().BoolVar(&approveWithoutAsking, "yes", false,
		"approve without the confirmation prompt")
	root.AddCommand(command)
}

func runTrustCommand(command *cobra.Command, approveWithoutAsking bool) error {
	currentSession, err := openSessionFor(command)
	if err != nil {
		return err
	}
	if !currentSession.ConfigPresent {
		if currentSession.IsHostlessProject() {
			return fmt.Errorf("this box has no host directory for %s",
				session.ProjectConfigFileName)
		}
		return fmt.Errorf("there is no %s in %s",
			session.ProjectConfigFileName, currentSession.Directory)
	}
	if currentSession.ConfigTrusted {
		ui.Progress("prison.toml is trusted")
		return nil
	}
	configurationContent := currentSession.ConfigContent
	projectConfiguration, err := config.LoadProject(
		currentSession.ConfigPath, configurationContent)
	if err != nil {
		return err
	}
	diffTool := resolveTrustDiffTool(currentSession)
	showConfigurationBeingTrusted(currentSession, configurationContent, diffTool)
	warnAboutWhatTheConfigurationGrants(projectConfiguration)
	if !approveWithoutAsking && !ui.Confirm("trust this file?") {
		return ui.Exit(1, "not trusted")
	}
	return recordTrustedConfiguration(currentSession, configurationContent)
}

func showConfigurationBeingTrusted(
	currentSession *session.Session, configurationContent []byte,
	diffTool string,
) {
	trustedCopyPath := currentSession.Project.TrustedConfigCopy()
	if _, err := os.Stat(trustedCopyPath); err != nil {
		ui.Progress("prison.toml was never trusted:")
		if diffTool != "" {
			difference, diffErr := unifiedDifferenceWithLabels(
				os.DevNull, "/dev/null", session.ProjectConfigFileName,
				configurationContent)
			if diffErr == nil {
				if err := pipeThroughCommand(
					diffTool, strings.NewReader(difference)); err == nil {
					fmt.Println()
					return
				} else {
					ui.Warn("%v", err)
				}
			}
		}
		fmt.Println(ui.Indent(string(configurationContent), "  "))
		return
	}
	difference, err := unifiedDifference(trustedCopyPath, configurationContent)
	if errors.Is(err, errNoDifference) {
		ui.Progress("prison.toml did not change:")
		fmt.Println(ui.Indent(string(configurationContent), "  "))
		return
	}
	ui.Progress("prison.toml changed after it was trusted:")
	if err != nil {
		printBothConfigurations(trustedCopyPath, configurationContent)
		return
	}
	if diffTool != "" {
		err = pipeThroughCommand(diffTool, strings.NewReader(difference))
		if err == nil {
			fmt.Println()
			return
		}
		ui.Warn("%v", err)
	}
	fmt.Print(withoutFileHeader(difference))
	fmt.Println()
}

func resolveTrustDiffTool(currentSession *session.Session) string {
	return resolveDiffTool(currentSession.Overrides, currentSession.Global)
}

func resolveDiffTool(overrides *config.Overrides, global *config.Global) string {
	diffTool := config.ResolveDiffTool(overrides, global)
	program := strings.Fields(diffTool)
	if len(program) == 0 {
		return ""
	}
	if _, err := exec.LookPath(program[0]); err != nil {
		ui.Warn("cannot use the diff tool `%s` because %s is not on PATH",
			diffTool, program[0])
		return ""
	}
	return diffTool
}

func unifiedDifference(
	trustedCopyPath string, currentContent []byte,
) (string, error) {
	return unifiedDifferenceWithLabels(
		trustedCopyPath, trustedConfigLabel, currentConfigLabel, currentContent)
}

func unifiedDifferenceWithLabels(
	beforePath, beforeLabel, afterLabel string, afterContent []byte,
) (string, error) {
	var beforeLines []string
	if beforePath != "" && beforePath != os.DevNull {
		beforeContent, err := os.ReadFile(beforePath)
		if err != nil {
			return "", err
		}
		beforeLines = textdiff.SplitLines(string(beforeContent))
	}
	afterLines := textdiff.SplitLines(string(afterContent))
	unified := textdiff.Unified(beforeLines, afterLines, beforeLabel, afterLabel, 3, true)
	if len(unified) == 0 {
		return "", errNoDifference
	}
	return strings.Join(unified, "\n") + "\n", nil
}

func withoutFileHeader(difference string) string {
	parts := strings.SplitAfterN(difference, "\n", 3)
	if len(parts) < 3 {
		return ""
	}
	return parts[2]
}

func printBothConfigurations(trustedCopyPath string, configurationContent []byte) {
	trustedContent, err := os.ReadFile(trustedCopyPath)
	if err == nil {
		fmt.Println("trusted file:")
		fmt.Println(ui.Indent(string(trustedContent), "  "))
	}
	fmt.Println("current file:")
	fmt.Println(ui.Indent(string(configurationContent), "  "))
}

func warnAboutWhatTheConfigurationGrants(projectConfiguration *config.Project) {
	if len(projectConfiguration.Setup.Commands) > 0 {
		ui.Warn("`[setup] commands` run in the box on the next `prison up`")
	}
	if projectConfiguration.Prison.Inmates != nil {
		ui.Warn("`[prison] inmates` sets the tools in the box")
	}
	if hasConfiguredInmatePlugins(projectConfiguration.Inmates) {
		ui.Warn("`[inmates.*]` installs plugins in the box on the next `prison up`")
	}
	if len(projectConfiguration.MCP.Servers) > 0 {
		ui.Warn("`[[mcp.servers]]` configures MCP servers in the box (commands run in the box; remote URLs extend egress)")
	}
	if len(projectConfiguration.Egress.Hosts) > 0 {
		ui.Warn("`[egress] hosts` lets the box reach more hosts")
	}
	if projectConfiguration.Box.Sudo != nil && *projectConfiguration.Box.Sudo {
		ui.Warn("`[box] sudo = true` gives root access in the box")
	}
}

func hasConfiguredInmatePlugins(inmates map[string]config.InmateConfig) bool {
	for _, entry := range inmates {
		if len(entry.Marketplaces) > 0 || len(entry.Plugins) > 0 {
			return true
		}
	}
	return false
}

func recordTrustedConfiguration(
	currentSession *session.Session, configurationContent []byte,
) error {
	ctx, cancel := commandContext()
	defer cancel()
	live, err := saveTrustedConfigAndPush(ctx, currentSession, configurationContent)
	if err != nil {
		return err
	}
	if live {
		ui.Progress("trusted prison.toml (applied live to running broker; run `prison up` if box or setup settings changed)")
		return nil
	}
	ui.Progress("trusted prison.toml. Run `prison up` to apply it")
	return nil
}

func saveTrustedConfigAndPush(
	ctx context.Context,
	currentSession *session.Session,
	configurationContent []byte,
) (bool, error) {
	record := currentSession.Record
	if record == nil {
		record = &state.ProjectRecord{
			Path:    currentSession.Directory,
			Created: time.Now(),
		}
	}
	digest := sha256.Sum256(configurationContent)
	hashHex := hex.EncodeToString(digest[:])
	record.TrustedConfigSHA256 = hashHex
	if err := currentSession.Project.SaveRecord(record); err != nil {
		return false, err
	}
	trustedCopyPath := currentSession.Project.TrustedConfigCopy()
	err := atomicfile.Write(
		trustedCopyPath, configurationContent, trustedConfigCopyMode)
	if err != nil {
		return false, err
	}
	currentSession.Record = record
	currentSession.ConfigPresent = true
	currentSession.ConfigTrusted = true
	currentSession.ConfigContent = configurationContent
	currentSession.ConfigHash = hashHex

	client := control.NewClient(currentSession.Root.BrokerSocket())
	if !client.Alive(ctx) {
		return false, nil
	}
	if err := pushTrustedConfigToBroker(ctx, currentSession, client, configurationContent); err != nil {
		ui.Warn("cannot push updated profile to the running broker: %v", err)
		return false, nil
	}
	return true, nil
}

func pushTrustedConfigToBroker(
	ctx context.Context,
	currentSession *session.Session,
	client *control.Client,
	configurationContent []byte,
) error {
	parsed, err := config.LoadProject(currentSession.ConfigPath, configurationContent)
	if err != nil {
		return err
	}
	inmateNames := config.ResolveInmates(
		currentSession.Overrides, parsed, currentSession.Global)
	inmates, err := currentSession.Registry.Load(inmateNames)
	if err != nil {
		return err
	}
	currentSession.Config = parsed
	currentSession.InmateNames = inmateNames
	currentSession.Inmates = inmates
	return client.UpdateProject(ctx, currentSession.Project.ID, control.ProjectUpdate{
		Profile: currentSession.Profile(),
	})
}
