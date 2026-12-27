package cli

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"prison/internal/config"
	"prison/internal/disksize"
	"prison/internal/isolator"
	"prison/internal/session"
	"prison/internal/state"
	"prison/internal/ui"
	"prison/internal/vault"
)

func (a *app) addLifecycleCommands(root *cobra.Command) {
	root.AddCommand(
		a.newDownCommand(),
		a.newRemoveCommand(),
		a.newListCommand(),
		a.newStatusCommand(),
		a.newPortsCommand(),
	)
}

func (a *app) newDownCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "down [box]",
		Short: "stop a box",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runDown(command, optionalBoxArgument(arguments))
		},
	}
}

func (a *app) newRemoveCommand() *cobra.Command {
	var removesState bool
	var assumeYes bool
	command := &cobra.Command{
		Use:   "rm [box]",
		Short: "remove a box and keep its state",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runRemove(command, optionalBoxArgument(arguments),
				removesState, assumeYes)
		},
	}
	command.Flags().BoolVar(&removesState, "state", false,
		"also remove the state directory")
	command.Flags().BoolVar(&assumeYes, "yes", false,
		"remove the state directory without the prompt")
	return command
}

func (a *app) newListCommand() *cobra.Command {
	var stateListing bool
	command := &cobra.Command{
		Use:   "list",
		Short: "list boxes and their projects",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runList(command, stateListing)
		},
	}
	command.Flags().BoolVar(&stateListing, "state", false,
		"list the state directories")
	return command
}

func (a *app) newStatusCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "status",
		Short: "show the state of this project",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runStatus(command, boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func (a *app) newPortsCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "ports",
		Short: "show the published ports of this box",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runPorts(command, boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func optionalBoxArgument(arguments []string) string {
	if len(arguments) == 0 {
		return ""
	}
	return arguments[0]
}

func (a *app) runDown(command *cobra.Command, boxArgument string) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	result, err := environment.StopBox(ctx, boxArgument)
	if err != nil {
		return err
	}
	if result.CheckpointDriftID != "" {
		fmt.Fprintf(environment.Console().OutWriter(),
			"the tree changed after checkpoint %s. "+
				"Run `prison checkpoint diff`\n",
			result.CheckpointDriftID)
	}
	return nil
}

func (a *app) runRemove(
	command *cobra.Command, boxArgument string, removesState, assumeYes bool,
) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	console := environment.Console()
	return environment.RemoveBox(ctx, session.RemoveBoxOptions{
		BoxArgument: boxArgument,
		RemoveState: removesState,
		AssumeYes:   assumeYes,
		OnStateRemoval: func(summary session.StateSummary) {
			announceStateRemoval(console, summary)
		},
	})
}

func announceStateRemoval(console *ui.Console, summary session.StateSummary) {
	console.Progress("removing %s (%s):", summary.ProjectDir, summary.Size)
	out := console.OutWriter()
	for _, item := range summary.Items {
		fmt.Fprintf(out, "  %s\n", item)
	}
}

func (a *app) runList(command *cobra.Command, stateListing bool) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	if stateListing {
		return runListState(ctx, environment)
	}
	if err := environment.Isolator.Require(ctx); err != nil {
		return err
	}
	boxes, err := environment.Isolator.ListBoxes(ctx)
	if err != nil {
		return err
	}
	suffix := "." + environment.Overrides.Domain
	rows := [][]string{{"BOX", "STATE", "PROJECT"}}
	for _, box := range boxes {
		if !strings.HasSuffix(box.Name, suffix) {
			continue
		}
		rows = append(rows, []string{
			box.Name,
			describeBoxPresence(box),
			describeBoxProject(environment, box.Name),
		})
	}
	console := environment.Console()
	if len(rows) == 1 {
		console.Progress("no boxes")
		return nil
	}
	return ui.Table(console.OutWriter(), rows)
}

func runListState(
	ctx context.Context, environment *session.Environment,
) error {
	console := environment.Console()
	projects, err := environment.Root.ListProjects()
	if err != nil {
		return err
	}
	if len(projects) == 0 {
		console.Progress("no state in %s", environment.Root.Path)
		return nil
	}
	boxes, isolatorIsReadable := readBoxesByName(ctx, environment)
	rows := [][]string{{"STATE", "SIZE", "BOX", "PROJECT"}}
	for _, project := range projects {
		size := "?"
		if _, err := os.Stat(project.Dir); err == nil {
			size = disksize.FormatBytes(disksize.AllocatedBytes(project.Dir))
		}
		boxColumn := "?"
		if isolatorIsReadable {
			boxColumn = "none"
			name := project.BoxName(environment.Overrides.Domain)
			if box, held := boxes[name]; held {
				boxColumn = describeBoxPresence(box)
			}
		}
		rows = append(rows, []string{
			project.ID, size, boxColumn, describeProjectOf(project),
		})
	}
	if err := ui.Table(console.OutWriter(), rows); err != nil {
		return err
	}
	if !isolatorIsReadable {
		console.Warn("cannot list the boxes")
	}
	return nil
}

func readBoxesByName(
	ctx context.Context, environment *session.Environment,
) (map[string]isolator.BoxInfo, bool) {
	if environment.Isolator.Require(ctx) != nil {
		return nil, false
	}
	listed, err := environment.Isolator.ListBoxes(ctx)
	if err != nil {
		return nil, false
	}
	boxes := make(map[string]isolator.BoxInfo, len(listed))
	for _, box := range listed {
		boxes[box.Name] = box
	}
	return boxes, true
}

func (a *app) runStatus(command *cobra.Command, boxArgument string) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := a.openSession(command, boxArgument)
	if err != nil {
		return err
	}
	current.WarnAboutUntrustedConfiguration()
	var rows [][]string
	if current.IsHostlessProject() {
		source := "(empty workspace)"
		if current.Record != nil && current.Record.Source != "" {
			source = current.Record.Source
		}
		rows = append(rows, []string{"source", source})
	} else {
		rows = append(rows, []string{"project", current.Directory})
	}
	if current.IsHostlessMode() {
		rows = append(rows, []string{
			"workspace",
			fmt.Sprintf("hostless (%s)", current.WorkspaceDiskSize()),
		})
	}
	rows = append(rows,
		[]string{"box", current.BoxName},
		[]string{"state", current.Project.Dir},
		[]string{"network", current.Overrides.Network},
		[]string{"sudo", describeSudo(current)},
		[]string{"inmates", describeStatusInmates(current)},
		[]string{"secrets", describeGrantedSecrets(current)},
	)
	out := current.Console().OutWriter()
	if err := current.Isolator.Require(ctx); err != nil {
		rows = append(rows, []string{"status", err.Error()})
		return ui.Table(out, rows)
	}
	box, err := current.Isolator.Box(ctx, current.BoxName)
	if err != nil {
		return err
	}
	rows = append(rows, []string{"status", describeBoxPresence(box)})
	return ui.Table(out, rows)
}

// runPorts reads the current configuration because the box record can hold
// older ports.
func (a *app) runPorts(command *cobra.Command, boxArgument string) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := a.openSession(command, boxArgument)
	if err != nil {
		return err
	}
	if err := current.RequireRunning(ctx); err != nil {
		return err
	}
	ports, err := current.ResolvePorts()
	if err != nil {
		return err
	}
	console := current.Console()
	if len(ports) == 0 {
		if current.IsHostlessMode() {
			console.Progress("this box publishes no ports. " +
				"Pass `--port` to `prison up` or set PRISON_PORTS")
			return nil
		}
		console.Progress("this box publishes no ports. " +
			"Set `[box] ports` in prison.toml")
		return nil
	}
	for _, mapping := range ports {
		printPortLine(console, mapping)
	}
	return nil
}

func describeSudo(current *session.Session) string {
	sudo := config.ResolveSudo(current.Overrides, current.Config)
	if current.Record != nil && current.Record.Box != nil {
		sudo = current.Record.Box.Sudo
	}
	if sudo {
		return "yes"
	}
	return "no"
}

func describeGrantedSecrets(current *session.Session) string {
	granted, err := current.Project.Grants()
	if err != nil {
		return "unreadable: " + err.Error()
	}
	return namesOrNone(granted)
}

func describeStatusInmates(current *session.Session) string {
	if len(current.InmateNames) == 0 {
		return "none"
	}
	profiles, err := current.Project.InmateAuthProfiles()
	if err != nil || len(profiles) == 0 {
		return strings.Join(current.InmateNames, " ")
	}
	formatted := make([]string, 0, len(current.InmateNames))
	for _, spec := range current.InmateNames {
		baseName, _ := config.SplitInmateSpec(spec)
		profileKey := baseName
		if inmate, ok := current.InmateByName(baseName); ok {
			profileKey = inmate.Name
		}
		if profile := profiles[profileKey]; profile != "" &&
			profile != vault.DefaultInmateProfile {
			formatted = append(formatted, fmt.Sprintf("%s (%s)", spec, profile))
		} else {
			formatted = append(formatted, spec)
		}
	}
	return strings.Join(formatted, " ")
}

func describeBoxProject(
	environment *session.Environment, boxName string,
) string {
	identifier := session.ProjectIDFromBoxName(
		boxName, environment.Overrides.Domain)
	if identifier == "" {
		return "(no state)"
	}
	project, err := environment.Root.ProjectByID(identifier)
	if err != nil {
		return "(no state)"
	}
	return describeProjectOf(project)
}

func describeProjectOf(project *state.Project) string {
	record, err := project.Record()
	if err != nil || record == nil {
		return "(no record)"
	}
	return describeProjectRecord(record)
}

func describeProjectRecord(record *state.ProjectRecord) string {
	if record == nil {
		return "(no record)"
	}
	if record.IsHostlessProject() {
		if record.Source != "" {
			return record.Source
		}
		return "(empty workspace)"
	}
	if record.Path == "" {
		return "(no record)"
	}
	if directoryIsPresent(record.Path) {
		return record.Path
	}
	return record.Path + " (gone)"
}

func describeBoxPresence(box isolator.BoxInfo) string {
	switch {
	case box.Running:
		return "running"
	case box.Exists:
		return "stopped"
	default:
		return "absent"
	}
}

func directoryIsPresent(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func namesOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, " ")
}
