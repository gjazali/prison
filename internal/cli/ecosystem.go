package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"prison/internal/atomicfile"
	"prison/internal/ecosystem"
	"prison/internal/session"
	"prison/internal/ui"
)

func (a *app) addEcosystemCommands(root *cobra.Command) {
	group := &cobra.Command{
		Use:   "ecosystem",
		Short: "manage ecosystem definitions and detect project settings",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runEcosystemList(command, "")
		},
	}
	group.AddCommand(
		a.newEcosystemInitCommand(),
		a.newEcosystemUpdateCommand(),
		a.newEcosystemListCommand(),
		a.newEcosystemShowCommand(),
	)
	root.AddCommand(group)
}

func (a *app) newEcosystemInitCommand() *cobra.Command {
	var source string
	var dryRun bool
	var assumeYes bool
	var noDocs bool
	command := &cobra.Command{
		Use:   "init",
		Short: "detect this project's ecosystems and propose edits to prison.toml",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runEcosystemInit(command, source, dryRun, assumeYes, noDocs)
		},
	}
	command.Flags().StringVar(&source, "source", "",
		"local ecosystem catalog directory to use instead of the installed catalog")
	command.Flags().BoolVar(&dryRun, "dry-run", false,
		"show the proposed prison.toml changes without writing")
	command.Flags().BoolVar(&assumeYes, "yes", false,
		"write prison.toml without prompting")
	command.Flags().BoolVar(&noDocs, "no-docs", false,
		"do not add official documentation hosts to [egress] hosts")
	return command
}

func (a *app) newEcosystemUpdateCommand() *cobra.Command {
	var ref string
	command := &cobra.Command{
		Use:   "update [source]",
		Short: "fetch or refresh the ecosystem catalog from a git URL or local directory",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			source := ""
			if len(arguments) == 1 {
				source = arguments[0]
			}
			return a.runEcosystemUpdate(command, source, ref)
		},
	}
	command.Flags().StringVar(&ref, "ref", "",
		"branch or tag to fetch")
	return command
}

func (a *app) newEcosystemListCommand() *cobra.Command {
	var source string
	command := &cobra.Command{
		Use:   "list",
		Short: "list ecosystems in the catalog",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runEcosystemList(command, source)
		},
	}
	command.Flags().StringVar(&source, "source", "",
		"local ecosystem catalog directory to read")
	return command
}

func (a *app) newEcosystemShowCommand() *cobra.Command {
	var source string
	command := &cobra.Command{
		Use:   "show <name>",
		Short: "show one ecosystem's definition",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runEcosystemShow(command, arguments[0], source)
		},
	}
	command.Flags().StringVar(&source, "source", "",
		"local ecosystem catalog directory to read")
	return command
}

func (a *app) runEcosystemUpdate(
	command *cobra.Command, source, ref string,
) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	catalog, origin, err := ecosystem.UpdateCatalog(
		ctx, source, ref, environment.Root.EcosystemsDir())
	if err != nil {
		return err
	}
	fmt.Fprintf(environment.Console().OutWriter(),
		"loaded %d ecosystem(s) from %s\n",
		len(catalog.Ecosystems), origin.Source)
	return nil
}

func (a *app) runEcosystemList(command *cobra.Command, source string) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	catalog, err := environment.LoadEcosystemCatalog(source)
	if err != nil {
		return err
	}
	rows := [][]string{{"NAME", "GROUP", "DESCRIPTION"}}
	for _, eco := range catalog.Ecosystems {
		group := eco.Group
		if group == "" {
			group = "-"
		}
		rows = append(rows, []string{eco.Name, group, eco.Description})
	}
	return ui.Table(environment.Console().OutWriter(), rows)
}

func (a *app) runEcosystemShow(
	command *cobra.Command, name, source string,
) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	catalog, err := environment.LoadEcosystemCatalog(source)
	if err != nil {
		return err
	}
	eco, ok := catalog.Get(name)
	if !ok {
		return fmt.Errorf(
			"no ecosystem called %q. Run `prison ecosystem list`", name)
	}
	out := environment.Console().OutWriter()
	writeField := func(key, value string) {
		fmt.Fprintf(out, "%-12s %s\n", key, value)
	}
	writeField("name", eco.Name)
	writeField("description", eco.Description)
	if eco.Group != "" {
		writeField("group",
			fmt.Sprintf("%s (priority %d)", eco.Group, eco.Priority))
	}
	if len(eco.Detect.Files) > 0 {
		writeField("files", strings.Join(eco.Detect.Files, ", "))
	}
	if len(eco.Detect.AllFiles) > 0 {
		writeField("all files", strings.Join(eco.Detect.AllFiles, ", "))
	}
	for _, matcher := range eco.Detect.Match {
		writeField("match",
			fmt.Sprintf("%s =~ %s", matcher.File, matcher.Pattern))
	}
	if len(eco.Box.Shadow) > 0 {
		writeField("shadow", strings.Join(eco.Box.Shadow, ", "))
	}
	for _, cmd := range eco.Setup.Commands {
		writeField("setup", cmd)
	}
	if len(eco.Checkpoint.Ignore) > 0 {
		writeField("ignore", strings.Join(eco.Checkpoint.Ignore, ", "))
	}
	for _, host := range eco.Egress.Hosts {
		writeField("egress", host)
	}
	for _, host := range eco.Egress.Docs {
		writeField("docs", host)
	}
	return nil
}

func (a *app) runEcosystemInit(
	command *cobra.Command, source string, dryRun, assumeYes, noDocs bool,
) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	catalog, err := environment.LoadEcosystemCatalog(source)
	if err != nil {
		return err
	}
	directory, err := environment.CurrentDirectory()
	if err != nil {
		return err
	}
	detection, err := ecosystem.Detect(directory, catalog)
	if err != nil {
		return err
	}
	console := environment.Console()
	out := console.OutWriter()
	if len(detection.Matched) == 0 {
		fmt.Fprintln(out, "no known ecosystems detected in this directory")
		return nil
	}

	names := make([]string, 0, len(detection.Matched))
	for _, eco := range detection.Matched {
		names = append(names, eco.Name)
	}
	fmt.Fprintf(out, "detected ecosystems: %s\n", strings.Join(names, ", "))

	configPath := filepath.Join(directory, session.ProjectConfigFileName)
	existing, err := os.ReadFile(configPath)
	existed := true
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			existed = false
			existing = nil
		} else {
			return fmt.Errorf("cannot read %s: %w", configPath, err)
		}
	}

	proposed, changed, err := ecosystem.ProposeProjectConfig(
		existing, detection, ecosystem.ProposeOptions{SkipDocs: noDocs})
	if err != nil {
		return err
	}
	if !changed {
		fmt.Fprintln(out,
			"prison.toml already includes the detected ecosystem settings")
		return nil
	}

	showProposedConfig(console, environment, existing, proposed, existed)
	if dryRun {
		return nil
	}
	if !assumeYes && !console.Confirm("write prison.toml?") {
		return ui.Exit(1, "not written")
	}
	if err := atomicfile.Write(configPath, proposed, 0o644); err != nil {
		return err
	}
	fmt.Fprintln(out, "wrote prison.toml. Run `prison trust` to approve it")
	return nil
}
