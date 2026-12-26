package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"prison/internal/broker/control"
	"prison/internal/plugin"
	"prison/internal/session"
	"prison/internal/ui"
)

func (a *app) addInmateCommands(root *cobra.Command) {
	group := &cobra.Command{
		Use:   "inmate",
		Short: "manage the tools that can go in a box",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInmateList(command)
		},
	}
	group.AddCommand(
		a.newInmateListCommand(),
		a.newInmateShowCommand(),
		a.newInmateInstallCommand(),
		a.newInmateUpdateCommand(),
		a.newInmateSyncCommand(),
		a.newInmateDefaultsCommand(),
		a.newInmateRemoveCommand(),
		a.newInmateTrustCommand(),
		a.newInmateAuthCommand(),
	)
	root.AddCommand(group)
}

func (a *app) newInmateListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "list inmates and their state",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInmateList(command)
		},
	}
}

func (a *app) newInmateShowCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "show <name>",
		Short: "show an inmate's manifest",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInmateShow(command, arguments[0])
		},
	}
}

func (a *app) newInmateInstallCommand() *cobra.Command {
	var requestedRef string
	var assumeYes bool
	command := &cobra.Command{
		Use:   "install <git-url>",
		Short: "install an inmate from a git URL",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInmateInstall(
				command, arguments[0], requestedRef, assumeYes)
		},
	}
	addInmateRefFlag(command, &requestedRef)
	addInmateYesFlag(command, &assumeYes)
	return command
}

func (a *app) newInmateUpdateCommand() *cobra.Command {
	var requestedRef string
	var assumeYes bool
	var updateAll bool
	command := &cobra.Command{
		Use:   "update [<name>]",
		Short: "update an inmate and rebuild this project's image",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			if updateAll && len(arguments) > 0 {
				return errors.New("cannot pass an inmate name with `--all`")
			}
			if updateAll && requestedRef != "" {
				return errors.New("cannot use `--ref` with `--all`")
			}
			if !updateAll && len(arguments) != 1 {
				return errors.New("pass an inmate name or `--all`")
			}
			if updateAll {
				return a.runInmateUpdateAll(command, assumeYes)
			}
			return a.runInmateUpdate(
				command, arguments[0], requestedRef, assumeYes)
		},
	}
	addInmateRefFlag(command, &requestedRef)
	addInmateYesFlag(command, &assumeYes)
	command.Flags().BoolVar(&updateAll, "all", false,
		"update every inmate enabled in this project")
	return command
}

func (a *app) newInmateSyncCommand() *cobra.Command {
	var syncAll bool
	command := &cobra.Command{
		Use:   "sync [<name>]",
		Short: "sync host configuration and defaults for inmates into this project's box",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			if syncAll && len(arguments) > 0 {
				return errors.New("cannot pass an inmate name with `--all`")
			}
			if !syncAll && len(arguments) != 1 {
				return errors.New("pass an inmate name or `--all`")
			}
			if syncAll {
				return a.runInmateSync(command, "")
			}
			return a.runInmateSync(command, arguments[0])
		},
	}
	command.Flags().BoolVar(&syncAll, "all", false,
		"sync every inmate enabled in this project")
	return command
}

func (a *app) newInmateDefaultsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "defaults [<name>]",
		Short: "show global default config directories seeded into new boxes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			name := ""
			if len(arguments) == 1 {
				name = arguments[0]
			}
			return a.runInmateDefaults(command, name)
		},
	}
}

func (a *app) newInmateRemoveCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <name>",
		Short: "uninstall an inmate",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInmateRemove(command, arguments[0])
		},
	}
}

func (a *app) newInmateTrustCommand() *cobra.Command {
	var assumeYes bool
	command := &cobra.Command{
		Use:   "trust <name>",
		Short: "approve a changed inmate again",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInmateTrust(command, arguments[0], assumeYes)
		},
	}
	addInmateYesFlag(command, &assumeYes)
	return command
}

func addInmateRefFlag(command *cobra.Command, target *string) {
	command.Flags().StringVar(target, "ref", "", "branch or tag to fetch")
}

func addInmateYesFlag(command *cobra.Command, target *bool) {
	command.Flags().BoolVar(target, "yes", false, "approve without the prompt")
}

func (a *app) runInmateList(command *cobra.Command) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	inmates, err := environment.Registry.List()
	if err != nil {
		return err
	}
	rows := [][]string{{"NAME", "ALIASES", "STATE", "DESCRIPTION"}}
	for _, inmate := range inmates {
		rows = append(rows, []string{
			inmate.Name,
			inmateAliasesText(inmate),
			inmateStateText(inmate),
			inmateDescriptionText(inmate),
		})
	}
	return ui.Table(environment.Console().OutWriter(), rows)
}

func (a *app) runInmateShow(command *cobra.Command, name string) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	inmate, err := environment.Registry.Get(name)
	if err != nil {
		return fmt.Errorf("%w. Run `prison inmate list`", err)
	}
	plugin.Describe(inmate, environment.Console().OutWriter())
	return nil
}

func (a *app) runInmateInstall(
	command *cobra.Command, url, requestedRef string, assumeYes bool,
) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	console := environment.Console()
	approve := inmateApprovalFunction(
		console, "install this inmate?", assumeYes)
	_, err = environment.Registry.Install(
		ctx, url, requestedRef, approve, console.OutWriter())
	return refuseUnapprovedInmate(err, "not installed")
}

func (a *app) runInmateUpdate(
	command *cobra.Command, name, requestedRef string, assumeYes bool,
) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	console := environment.Console()
	approve := inmateApprovalFunction(
		console, "install this inmate?", assumeYes)
	result, err := environment.UpdateInmate(ctx, name, requestedRef, approve)
	if err != nil {
		return refuseUnapprovedInmate(err, "not changed")
	}
	printInmateUpdateResult(console, result, false)
	return nil
}

func (a *app) runInmateUpdateAll(
	command *cobra.Command, assumeYes bool,
) error {
	current, err := a.openSession(command, "")
	if err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	console := current.Console()
	approve := inmateApprovalFunction(
		console, "install this inmate?", assumeYes)
	result, err := current.UpdateAllInmates(ctx, approve)
	if err != nil {
		return refuseUnapprovedInmate(err, "not changed")
	}
	printInmateUpdateResult(console, result, true)
	return nil
}

func printInmateUpdateResult(
	console *ui.Console, result *session.InmateUpdateResult, all bool,
) {
	out := console.OutWriter()
	if result.NoEnabledInmates {
		fmt.Fprintln(out, "no inmates enabled in this project")
		return
	}
	for _, pinned := range result.Pinned {
		if all {
			fmt.Fprintf(out, "the %s inmate is pinned to %s in this project\n",
				pinned.Name, pinned.Version)
		} else {
			fmt.Fprintf(out,
				"the %s inmate is pinned to %s in this project; "+
					"edit prison.toml to change its version\n",
				pinned.Name, pinned.Version)
		}
	}
	if result.BumpedOnly {
		fmt.Fprintf(out,
			"updated %s. Projects using it will rebuild on the next "+
				"`prison build` or `prison up`\n",
			result.InmateName)
		return
	}
	if result.SkippedRebuild || result.RebuiltTag == "" {
		return
	}
	fmt.Fprintf(out, "%s\n", result.RebuiltTag)
	if result.NeedsRecreate {
		console.Progress("run `prison up --recreate` to apply the updated image")
	}
}

func (a *app) runInmateSync(command *cobra.Command, name string) error {
	current, err := a.openSession(command, "")
	if err != nil {
		return err
	}
	current.WarnAboutUntrustedConfiguration()
	console := current.Console()
	out := console.OutWriter()

	targets, err := current.ResolveInmateSyncTargets(name)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		fmt.Fprintln(out, "no inmates enabled in this project")
		return nil
	}

	ctx, cancel := commandContext()
	defer cancel()
	var client control.BrokerControl
	if candidate := current.BrokerControl(); candidate != nil &&
		candidate.Alive(ctx) {
		client = candidate
	}

	reports := current.SyncInmatesFromHost(ctx, client, targets)
	var errs []error
	for _, report := range reports {
		if report.Error != nil {
			errs = append(errs,
				fmt.Errorf("%s: %w", report.Inmate.Name, report.Error))
			continue
		}
		for _, note := range report.Result.Notes {
			console.Warn("%s: %s", report.Inmate.Name, note)
		}
		switch {
		case len(report.Result.Carried) > 0 && len(report.Result.Removed) > 0:
			fmt.Fprintf(out, "%s: synced %s; removed %s\n",
				report.Inmate.Name,
				strings.Join(report.Result.Carried, ", "),
				strings.Join(report.Result.Removed, ", "))
		case len(report.Result.Carried) > 0:
			fmt.Fprintf(out, "%s: synced %s\n",
				report.Inmate.Name,
				strings.Join(report.Result.Carried, ", "))
		case len(report.Result.Removed) > 0:
			fmt.Fprintf(out, "%s: removed %s\n",
				report.Inmate.Name,
				strings.Join(report.Result.Removed, ", "))
		default:
			fmt.Fprintf(out, "%s: nothing to sync\n", report.Inmate.Name)
		}
	}
	return errors.Join(errs...)
}

func (a *app) runInmateDefaults(command *cobra.Command, name string) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	out := environment.Console().OutWriter()
	if name != "" {
		inmate, err := environment.Registry.Get(name)
		if err != nil {
			return fmt.Errorf("%w. Run `prison inmate list`", err)
		}
		dir := environment.Root.InmateDefaultDir(inmate.Name)
		files, err := plugin.ListDefaultFiles(dir)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "inmate  %s\n", inmate.Name)
		fmt.Fprintf(out, "path    %s\n", dir)
		if len(files) == 0 {
			fmt.Fprintln(out,
				"files   none (place Linux-safe files here to seed new boxes)")
			return nil
		}
		fmt.Fprintln(out, "files")
		for _, file := range files {
			fmt.Fprintf(out, "  %s\n", file)
		}
		return nil
	}

	inmates, err := environment.Registry.List()
	if err != nil {
		return err
	}
	rows := [][]string{{"INMATE", "PATH", "FILES"}}
	for _, inmate := range inmates {
		dir := environment.Root.InmateDefaultDir(inmate.Name)
		files, err := plugin.ListDefaultFiles(dir)
		if err != nil {
			rows = append(rows,
				[]string{inmate.Name, dir, "error: " + err.Error()})
			continue
		}
		summary := "-"
		if len(files) > 0 {
			summary = strings.Join(files, ", ")
		}
		rows = append(rows, []string{inmate.Name, dir, summary})
	}
	return ui.Table(out, rows)
}

func (a *app) runInmateRemove(command *cobra.Command, name string) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	if err := environment.Registry.Remove(name); err != nil {
		return err
	}
	fmt.Fprintf(environment.Console().OutWriter(),
		"removed the %s inmate\n", name)
	return nil
}

func (a *app) runInmateTrust(
	command *cobra.Command, name string, assumeYes bool,
) error {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	console := environment.Console()
	approve := inmateApprovalFunction(
		console, "approve this inmate?", assumeYes)
	_, err = environment.Registry.Trust(name, approve, console.OutWriter())
	return refuseUnapprovedInmate(err, "not approved")
}

func refuseUnapprovedInmate(err error, message string) error {
	if errors.Is(err, plugin.ErrNotApproved) {
		return ui.Exit(1, "%s", message)
	}
	return err
}

func inmateAliasesText(inmate *plugin.Inmate) string {
	if len(inmate.Inmate.Aliases) == 0 {
		return "-"
	}
	return strings.Join(inmate.Inmate.Aliases, ", ")
}

func inmateStateText(inmate *plugin.Inmate) string {
	switch {
	case inmate.Bundled:
		return "bundled"
	case inmate.Trusted:
		return "installed"
	default:
		return "installed, not approved"
	}
}

func inmateDescriptionText(inmate *plugin.Inmate) string {
	if inmate.Problem != nil {
		return "unusable: " + inmate.Problem.Error()
	}
	return inmate.Inmate.Description
}
