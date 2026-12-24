package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

const snapshotsDirectoryName = "snapshots"

const shadowDirectoryName = "shadow"

func init() {
	registerGroup(addLifecycleCommands)
}

func addLifecycleCommands(root *cobra.Command) {
	root.AddCommand(
		newDownCommand(),
		newRemoveCommand(),
		newListCommand(),
		newStatusCommand(),
		newPortsCommand(),
	)
}

func newDownCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "down [box]",
		Short: "stop a box",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runDown(optionalBoxArgument(arguments))
		},
	}
}

func newRemoveCommand() *cobra.Command {
	var removesState bool
	var assumeYes bool
	command := &cobra.Command{
		Use:   "rm [box]",
		Short: "remove a box and keep its state",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runRemove(
				optionalBoxArgument(arguments), removesState, assumeYes)
		},
	}
	command.Flags().BoolVar(&removesState, "state", false,
		"also remove the state directory")
	command.Flags().BoolVar(&assumeYes, "yes", false,
		"remove the state directory without the prompt")
	return command
}

func newListCommand() *cobra.Command {
	var stateListing bool
	command := &cobra.Command{
		Use:   "list",
		Short: "list boxes and their projects",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runList(command, stateListing)
		},
	}
	command.Flags().BoolVar(&stateListing, "state", false,
		"list the state directories")
	return command
}

func newStatusCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "status",
		Short: "show the state of this project",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runStatus(command, boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func newPortsCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "ports",
		Short: "show the published ports of this box",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runPorts(boxArgument)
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

func runDown(boxArgument string) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := loadEnvironment()
	if err != nil {
		return err
	}
	if err := environment.Isolator.Require(ctx); err != nil {
		return err
	}
	effectiveBox := strings.TrimSpace(boxArgument)
	if effectiveBox == "" {
		effectiveBox = strings.TrimSpace(environment.Overrides.Box)
	}
	project, err := environment.ResolveBoxArgument(effectiveBox)
	if err != nil {
		return err
	}
	boxName := project.BoxName(environment.Overrides.Domain)
	box, err := environment.Isolator.Box(ctx, boxName)
	if err != nil {
		return err
	}
	if !box.Exists {
		if effectiveBox == "" {
			return fmt.Errorf("there is no box for this project. Run `prison up`")
		}
		return fmt.Errorf("no box for %s. Run `prison list`", effectiveBox)
	}
	ui.Progress("stopping %s", boxName)
	environment.UnpublishPorts(ctx, boxName)
	clearProjectTempEgress(ctx, environment, boxName)
	if err := environment.Isolator.Stop(ctx, boxName); err != nil {
		return err
	}
	if effectiveBox == "" {
		if current, err := environment.OpenCurrent(); err == nil {
			reportCheckpointDrift(current)
		}
	}
	return nil
}

func runRemove(boxArgument string, removesState, assumeYes bool) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := loadEnvironment()
	if err != nil {
		return err
	}
	if err := environment.Isolator.Require(ctx); err != nil {
		return err
	}
	effectiveBox := strings.TrimSpace(boxArgument)
	if effectiveBox == "" {
		effectiveBox = strings.TrimSpace(environment.Overrides.Box)
	}
	project, err := environment.ResolveBoxArgument(effectiveBox)
	if err != nil {
		return err
	}
	boxName := project.BoxName(environment.Overrides.Domain)
	box, err := environment.Isolator.Box(ctx, boxName)
	if err != nil {
		return err
	}
	if !removesState {
		return removeBoxOnly(ctx, environment, project, boxName,
			box.Exists, effectiveBox)
	}
	return removeBoxAndState(ctx, environment, project, boxName,
		box.Exists, effectiveBox, assumeYes)
}

func removeBoxOnly(ctx context.Context, environment *session.Environment,
	project *state.Project, boxName string, boxExists bool,
	boxArgument string) error {
	if !boxExists {
		if boxArgument == "" {
			return fmt.Errorf("there is no box for this project. " +
				"Run `prison rm --state` to remove the state")
		}
		return fmt.Errorf("no box for %s. Run `prison list`", boxArgument)
	}
	if err := destroyBox(ctx, environment, boxName); err != nil {
		return err
	}
	if err := forgetBoxShape(project); err != nil {
		return err
	}
	ui.Progress("state kept at %s", project.Dir)
	return nil
}

func removeBoxAndState(ctx context.Context,
	environment *session.Environment, project *state.Project, boxName string,
	boxExists bool, boxArgument string, assumeYes bool) error {
	stateExists := directoryIsPresent(project.Dir)
	if !boxExists && !stateExists {
		if boxArgument == "" {
			return fmt.Errorf("there is no box and no state for this project")
		}
		return fmt.Errorf("no box and no state for %s. "+
			"Run `prison list --state`", boxArgument)
	}
	if stateExists {
		announceStateRemoval(project)
		if !assumeYes && !ui.Confirm("remove it?") {
			return ui.Exit(1, "canceled")
		}
	}
	if boxExists {
		if err := destroyBox(ctx, environment, boxName); err != nil {
			return err
		}
	}
	if stateExists {
		if err := project.Remove(); err != nil {
			return err
		}
		ui.Progress("removed %s", project.Dir)
	}
	return nil
}

func destroyBox(ctx context.Context, environment *session.Environment,
	boxName string) error {
	environment.UnpublishPorts(ctx, boxName)
	clearProjectTempEgress(ctx, environment, boxName)
	_ = environment.Isolator.Stop(ctx, boxName)
	if err := environment.Isolator.Delete(ctx, boxName); err != nil {
		box, lookupError := environment.Isolator.Box(ctx, boxName)
		if lookupError != nil || box.Exists {
			return err
		}
	}
	ui.Progress("removed %s", boxName)
	return nil
}

// forgetBoxShape clears the recorded box so that the next `prison up` uses
// the current configuration.
func forgetBoxShape(project *state.Project) error {
	record, err := project.Record()
	if err != nil || record == nil {
		return err
	}
	record.Box = nil
	record.SetupSignature = ""
	return project.SaveRecord(record)
}

func announceStateRemoval(project *state.Project) {
	size := "an unknown amount"
	if _, err := os.Stat(project.Dir); err == nil {
		size = disksize.FormatBytes(disksize.AllocatedBytes(project.Dir))
	}
	ui.Progress("removing %s (%s):", project.Dir, size)
	if fileHasContent(project.WorkspaceDisk()) {
		fmt.Println("  the workspace disk")
	}
	for _, name := range childDirectoryNames(project.HomesDir()) {
		fmt.Printf("  the %s home directory\n", name)
	}
	shadowRoot := filepath.Join(project.Dir, shadowDirectoryName)
	for _, name := range childDirectoryNames(shadowRoot) {
		fmt.Printf("  %s (rebuilt on the next `prison up`)\n", name)
	}
	snapshots := filepath.Join(project.CheckpointsDir(), snapshotsDirectoryName)
	if directoryIsPresent(snapshots) {
		fmt.Println("  all checkpoints")
	}
	if len(childDirectoryNames(project.MiseDir())) > 0 {
		fmt.Println("  installed mise runtimes")
	}
	if fileHasContent(project.EgressAllowFile()) {
		fmt.Println("  the egress allowlist")
	}
	if granted, err := project.Grants(); err == nil && len(granted) > 0 {
		fmt.Println("  the secret grants")
	}
	if profiles, err := project.InmateAuthProfiles(); err == nil && len(profiles) > 0 {
		fmt.Println("  the inmate auth profile overrides")
	}
}

func runList(command *cobra.Command, stateListing bool) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := loadEnvironment()
	if err != nil {
		return err
	}
	if stateListing {
		return runListState(ctx, command, environment)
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
	if len(rows) == 1 {
		ui.Progress("no boxes")
		return nil
	}
	return ui.Table(command.OutOrStdout(), rows)
}

func runListState(ctx context.Context, command *cobra.Command,
	environment *session.Environment) error {
	projects, err := environment.Root.ListProjects()
	if err != nil {
		return err
	}
	if len(projects) == 0 {
		ui.Progress("no state in %s", environment.Root.Path)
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
	if err := ui.Table(command.OutOrStdout(), rows); err != nil {
		return err
	}
	if !isolatorIsReadable {
		ui.Warn("cannot list the boxes")
	}
	return nil
}

func readBoxesByName(ctx context.Context,
	environment *session.Environment) (map[string]isolator.BoxInfo, bool) {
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

func runStatus(command *cobra.Command, boxArgument string) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := openSessionForBox(boxArgument)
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
	if err := current.Isolator.Require(ctx); err != nil {
		rows = append(rows, []string{"status", err.Error()})
		return ui.Table(command.OutOrStdout(), rows)
	}
	box, err := current.Isolator.Box(ctx, current.BoxName)
	if err != nil {
		return err
	}
	rows = append(rows, []string{"status", describeBoxPresence(box)})
	return ui.Table(command.OutOrStdout(), rows)
}

// runPorts reads the current configuration because the box record can hold
// older ports.
func runPorts(boxArgument string) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := openSessionForBox(boxArgument)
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
	if len(ports) == 0 {
		if current.IsHostlessMode() {
			ui.Progress("this box publishes no ports. " +
				"Pass `--port` to `prison up` or set PRISON_PORTS")
			return nil
		}
		ui.Progress("this box publishes no ports. " +
			"Set `[box] ports` in prison.toml")
		return nil
	}
	for _, mapping := range ports {
		printPortLine(mapping)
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
		if profile := profiles[profileKey]; profile != "" && profile != vault.DefaultInmateProfile {
			formatted = append(formatted, fmt.Sprintf("%s (%s)", spec, profile))
		} else {
			formatted = append(formatted, spec)
		}
	}
	return strings.Join(formatted, " ")
}

func describeBoxProject(environment *session.Environment,
	boxName string) string {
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

func reportCheckpointDrift(current *session.Session) {
	if current == nil || current.IsHostlessMode() || current.Directory == "" {
		return
	}
	snapshots := filepath.Join(
		current.Project.CheckpointsDir(), snapshotsDirectoryName)
	if !directoryIsPresent(snapshots) {
		return
	}
	store, err := openCheckpointStore(current)
	if err != nil {
		return
	}
	identifier, err := store.DiffTarget("")
	if err != nil {
		return
	}
	changes, _, _, _, err := store.Diff(identifier)
	if err != nil || changes.Empty() {
		return
	}
	fmt.Printf("the tree changed after checkpoint %s. "+
		"Run `prison checkpoint diff`\n", identifier)
}

func childDirectoryNames(directory string) []string {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names
}

func directoryIsPresent(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func fileHasContent(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func namesOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, " ")
}
