package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"prison/internal/checkpoint"
	"prison/internal/config"
	"prison/internal/session"
	"prison/internal/ui"
)

func init() {
	registerGroup(addCheckpointCommands)
}

const checkpointSubcommands = "take, list, diff, merge, pick, restore, " +
	"back, forward, rename, remove, or prune"

func addCheckpointCommands(root *cobra.Command) {
	group := &cobra.Command{
		Use:   "checkpoint",
		Short: "save and restore the project tree",
		Args: func(command *cobra.Command, arguments []string) error {
			if len(arguments) == 0 {
				return nil
			}
			return fmt.Errorf("unknown checkpoint subcommand %s. Use %s",
				arguments[0], checkpointSubcommands)
		},
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointTake("", false)
		},
	}
	group.AddCommand(
		newCheckpointTakeCommand(),
		newCheckpointListCommand(),
		newCheckpointDiffCommand(),
		newCheckpointRestoreCommand(),
		newCheckpointMergeCommand(),
		newCheckpointPickCommand(),
		newCheckpointBackCommand(),
		newCheckpointForwardCommand(),
		newCheckpointRenameCommand(),
		newCheckpointRemoveCommand(),
		newCheckpointPruneCommand(),
	)
	root.AddCommand(group)
}

func newCheckpointTakeCommand() *cobra.Command {
	var label string
	var allowEmpty bool
	command := &cobra.Command{
		Use:   "take [note...]",
		Short: "save the tree as a checkpoint",
		Args:  cobra.ArbitraryArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			note := label
			if note == "" {
				note = strings.Join(arguments, " ")
			}
			return runCheckpointTake(note, allowEmpty)
		},
	}
	command.Flags().StringVar(&label, "label", "",
		"checkpoint label")
	command.Flags().BoolVar(&allowEmpty, "allow-empty", false,
		"record a checkpoint even when nothing changed since HEAD")
	return command
}

func newCheckpointListCommand() *cobra.Command {
	var manualOnly bool
	command := &cobra.Command{
		Use:   "list",
		Short: "list the checkpoints",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointList(manualOnly)
		},
	}
	command.Flags().BoolVar(&manualOnly, "manual", false,
		"hide automatic checkpoints")
	return command
}

func newCheckpointDiffCommand() *cobra.Command {
	var full bool
	command := &cobra.Command{
		Use:   "diff [id] [to-id] [-- path...]",
		Short: "show changes since a checkpoint or between two checkpoints",
		Args:  cobra.ArbitraryArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointDiff(arguments, command.ArgsLenAtDash(), full)
		},
	}
	command.Flags().BoolVar(&full, "full", false,
		"print full diffs with no line limits")
	return command
}

func newCheckpointRestoreCommand() *cobra.Command {
	var options checkpoint.RestoreOptions
	command := &cobra.Command{
		Use:   "restore <id> [path...]",
		Short: "restore the tree (or specific paths) to a checkpoint",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			options.Paths = arguments[1:]
			return runCheckpointRestore(arguments[0], options)
		},
	}
	command.Flags().BoolVar(&options.Git, "git", false,
		"also restore recorded git refs and HEAD")
	command.Flags().BoolVar(&options.PruneRefs, "prune-refs", false,
		"with --git, delete local branches and tags created after the checkpoint")
	return command
}

func newCheckpointMergeCommand() *cobra.Command {
	var base string
	var dryRun bool
	command := &cobra.Command{
		Use:   "merge <id>",
		Short: "merge the tree with a checkpoint",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointMerge(arguments[0], base, dryRun)
		},
	}
	command.Flags().StringVar(&base, "base", "",
		"common base checkpoint")
	command.Flags().BoolVar(&dryRun, "dry-run", false,
		"show the result but write no files")
	return command
}

func newCheckpointPickCommand() *cobra.Command {
	var from string
	var dryRun bool
	command := &cobra.Command{
		Use:   "pick <id> [path...]",
		Short: "apply the changes of one checkpoint to the tree",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointPick(
				arguments[0], from, arguments[1:], dryRun)
		},
	}
	command.Flags().StringVar(&from, "from", "",
		"checkpoint to compare against")
	command.Flags().BoolVar(&dryRun, "dry-run", false,
		"show the result but write no files")
	return command
}

func newCheckpointBackCommand() *cobra.Command {
	var options checkpoint.RestoreOptions
	command := &cobra.Command{
		Use:   "back",
		Short: "restore the previous checkpoint",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointStep(-1, options)
		},
	}
	command.Flags().BoolVar(&options.Git, "git", false,
		"also restore recorded git refs and HEAD")
	command.Flags().BoolVar(&options.PruneRefs, "prune-refs", false,
		"with --git, delete local branches and tags created after the checkpoint")
	return command
}

func newCheckpointForwardCommand() *cobra.Command {
	var options checkpoint.RestoreOptions
	command := &cobra.Command{
		Use:   "forward",
		Short: "restore the next checkpoint",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointStep(1, options)
		},
	}
	command.Flags().BoolVar(&options.Git, "git", false,
		"also restore recorded git refs and HEAD")
	command.Flags().BoolVar(&options.PruneRefs, "prune-refs", false,
		"with --git, delete local branches and tags created after the checkpoint")
	return command
}

func newCheckpointRenameCommand() *cobra.Command {
	var clearLabel bool
	command := &cobra.Command{
		Use:   "rename <id> [label...]",
		Short: "change a checkpoint's label",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			if clearLabel && len(arguments) > 1 {
				return fmt.Errorf("cannot pass a label with `--clear`")
			}
			if !clearLabel && len(arguments) < 2 {
				return fmt.Errorf("pass a new label or `--clear`")
			}
			label := ""
			if !clearLabel {
				label = strings.Join(arguments[1:], " ")
			}
			return runCheckpointRename(arguments[0], label)
		},
	}
	command.Flags().BoolVar(&clearLabel, "clear", false,
		"remove the checkpoint's label")
	return command
}

func newCheckpointRemoveCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <id>",
		Short: "remove a checkpoint",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointRemove(arguments[0])
		},
	}
}

func newCheckpointPruneCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "prune",
		Short: "delete unused stored data",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointPrune()
		},
	}
}

func openCheckpointStore(current *session.Session) (*checkpoint.Store, error) {
	if current == nil || current.IsHostlessMode() || current.Directory == "" {
		return nil, fmt.Errorf(
			"checkpoints are not available in hostless mode because workspace files stay inside the box")
	}
	patterns := append([]string(nil), checkpoint.DefaultIgnores...)
	if current.Config != nil {
		patterns = append(patterns, current.Config.Checkpoint.Ignore...)
	}
	for _, shadowed := range current.ShadowPaths() {
		patterns = append(patterns, shadowed+"/")
	}
	store, err := checkpoint.Open(current.Project.CheckpointsDir(), current.Directory,
		checkpoint.NewIgnore(patterns))
	if err != nil {
		return nil, err
	}
	store.UseGitignore = config.ResolveCheckpointGitignore(
		current.Config, current.Global)
	return store, nil
}

func openCheckpointSession() (*session.Session, *checkpoint.Store, error) {
	current, err := openSession()
	if err != nil {
		return nil, nil, err
	}
	current.WarnAboutUntrustedConfiguration()
	store, err := openCheckpointStore(current)
	if err != nil {
		return nil, nil, err
	}
	return current, store, nil
}

func openLockedCheckpointSession() (*session.Session, *checkpoint.Store, func(), error) {
	current, store, err := openCheckpointSession()
	if err != nil {
		return nil, nil, nil, err
	}
	unlock, err := store.Lock()
	if err != nil {
		return nil, nil, nil, err
	}
	return current, store, unlock, nil
}

func openLockedCheckpointStore() (*checkpoint.Store, func(), error) {
	_, store, unlock, err := openLockedCheckpointSession()
	return store, unlock, err
}

func resolveMaxAutoCheckpoints(current *session.Session) int {
	if current == nil {
		return config.DefaultMaxAutoCheckpoints
	}
	return config.ResolveCheckpointMaxAuto(current.Config, current.Global)
}

func runCheckpointTake(label string, allowEmpty bool) error {
	current, store, unlock, err := openLockedCheckpointSession()
	if err != nil {
		return err
	}
	defer unlock()

	ifChanged := !allowEmpty
	if ifChanged && label != "" {
		if head, ok := store.Head(); ok {
			if headMeta, metaErr := store.Metadata(head); metaErr == nil &&
				(headMeta.Automatic || headMeta.Label != label) {
				ifChanged = false
			}
		}
	}

	recorded, created, err := store.TakeWithOptions(label, checkpoint.TakeOptions{
		IfChanged:    ifChanged,
		MaxAutomatic: resolveMaxAutoCheckpoints(current),
	})
	if err != nil {
		return err
	}
	reportCheckpointSkips(recorded.Skipped)
	reportCheckpointWarnings(recorded.Warnings)
	if !created {
		fmt.Printf("no changes since checkpoint %s\n", recorded.ID)
		return nil
	}
	fmt.Printf("checkpoint %s recorded, %d entries\n",
		recorded.ID, recorded.Entries)
	return nil
}

func runCheckpointList(manualOnly bool) error {
	_, store, err := openCheckpointSession()
	if err != nil {
		return err
	}
	recorded, err := store.List()
	if err != nil {
		return err
	}
	if manualOnly {
		filtered := recorded[:0]
		for _, entry := range recorded {
			if !entry.Automatic {
				filtered = append(filtered, entry)
			}
		}
		recorded = filtered
	}
	if len(recorded) == 0 {
		fmt.Println("no checkpoints")
		return nil
	}
	head, hasHead := store.Head()
	for _, entry := range recorded {
		marker := "  "
		if hasHead && entry.ID == head {
			marker = "->"
		}
		moment := "?"
		if !entry.Time.IsZero() {
			moment = entry.Time.Format(time.RFC3339)
		}
		row := fmt.Sprintf("%s %s  %-26s%7d entries  %s",
			marker, entry.ID, moment, entry.Entries, entry.Label)
		fmt.Println(strings.TrimRight(row, " "))
	}
	return nil
}

func reportCheckpointSkips(skipped []checkpoint.Skipped) {
	for _, entry := range skipped {
		ui.Warn("%s is not in the checkpoint: %s", entry.Path, entry.Reason)
	}
}

func reportCheckpointWarnings(warnings []string) {
	for _, warning := range warnings {
		ui.Warn("%s", warning)
	}
}

func runCheckpointRestore(wanted string, options checkpoint.RestoreOptions) error {
	current, store, unlock, err := openLockedCheckpointSession()
	if err != nil {
		return err
	}
	defer unlock()
	identifier, err := store.Resolve(wanted)
	if err != nil {
		return err
	}
	limited := make([]string, 0, len(options.Paths))
	for _, pathArg := range options.Paths {
		relative, relErr := store.RelativePath(pathArg)
		if relErr != nil {
			return relErr
		}
		limited = append(limited, relative)
	}
	options.Paths = limited
	options.MaxAutomatic = resolveMaxAutoCheckpoints(current)
	result, restoreErr := store.RestoreWithOptions(identifier, options)
	if result.Automatic != "" {
		fmt.Printf("current tree recorded as checkpoint %s\n",
			result.Automatic)
	}
	if restoreErr != nil {
		reportCheckpointWarnings(result.Warnings)
		return restoreErr
	}
	printCheckpointRestore(identifier, result)
	return nil
}

func runCheckpointStep(direction int, options checkpoint.RestoreOptions) error {
	_, store, unlock, err := openLockedCheckpointSession()
	if err != nil {
		return err
	}
	defer unlock()
	identifier, err := store.Step(direction)
	if err != nil {
		return err
	}
	result, err := store.RestoreWithoutAutomaticWithOptions(identifier, options)
	if err != nil {
		reportCheckpointWarnings(result.Warnings)
		return err
	}
	printCheckpointRestore(identifier, result)
	return nil
}

func printCheckpointRestore(identifier string,
	result checkpoint.RestoreResult) {
	reportCheckpointWarnings(result.Warnings)
	for _, unmatched := range result.Unmatched {
		ui.Warn("checkpoint %s and the working tree have no path %s",
			identifier, unmatched)
	}
	fmt.Printf("restored checkpoint %s: %d entries in place, %d removed\n",
		identifier, result.Written, result.Removed)
	if result.Git != nil {
		parts := []string{fmt.Sprintf("%d ref(s) updated", result.Git.RestoredRefs)}
		if result.Git.HeadChanged {
			parts = append(parts, "HEAD restored")
		}
		if result.Git.ObjectsRestored > 0 {
			parts = append(parts, fmt.Sprintf("%d archived object(s) recovered",
				result.Git.ObjectsRestored))
		}
		fmt.Printf("restored git state: %s\n", strings.Join(parts, ", "))
		if len(result.Git.KeptNewRefs) > 0 {
			fmt.Printf("kept newer git ref(s): %s\n",
				strings.Join(result.Git.KeptNewRefs, ", "))
		}
		if len(result.Git.PrunedRefs) > 0 {
			fmt.Printf("pruned newer git ref(s): %s\n",
				strings.Join(result.Git.PrunedRefs, ", "))
		}
	} else if len(result.GitDrift) > 0 {
		ui.Warn("git HEAD or refs differ from checkpoint %s (%d change(s)); "+
			"pass `--git` to also restore git state",
			identifier, len(result.GitDrift))
	}
}

func runCheckpointMerge(wanted, base string, dryRun bool) error {
	current, store, unlock, err := openLockedCheckpointSession()
	if err != nil {
		return err
	}
	defer unlock()
	result, err := store.Merge(wanted, checkpoint.MergeOptions{
		BaseID:       base,
		DryRun:       dryRun,
		MaxAutomatic: resolveMaxAutoCheckpoints(current),
	})
	reportCheckpointWarnings(result.Warnings)
	if err != nil {
		return err
	}
	if err := checkpoint.WriteMergeReport(
		os.Stdout, result, result.BaseID, result.TheirsID, dryRun); err != nil {
		return err
	}
	if result.Conflicted > 0 {
		return ui.Exit(1, "")
	}
	return nil
}

func runCheckpointPick(
	wanted, from string, paths []string, dryRun bool) error {
	current, store, unlock, err := openLockedCheckpointSession()
	if err != nil {
		return err
	}
	defer unlock()
	limited := make([]string, 0, len(paths))
	for _, path := range paths {
		relative, err := store.RelativePath(path)
		if err != nil {
			return err
		}
		limited = append(limited, relative)
	}
	result, err := store.Pick(wanted, checkpoint.PickOptions{
		From:         from,
		Paths:        limited,
		DryRun:       dryRun,
		MaxAutomatic: resolveMaxAutoCheckpoints(current),
	})
	reportCheckpointWarnings(result.Warnings)
	if err != nil {
		return err
	}
	if err := checkpoint.WritePickReport(
		os.Stdout, result, dryRun); err != nil {
		return err
	}
	if result.Conflicted > 0 {
		return ui.Exit(1, "")
	}
	return nil
}

func runCheckpointRename(wanted, label string) error {
	store, unlock, err := openLockedCheckpointStore()
	if err != nil {
		return err
	}
	defer unlock()
	identifier, err := store.Rename(wanted, label)
	if err != nil {
		return err
	}
	if label == "" {
		fmt.Printf("cleared label of checkpoint %s\n", identifier)
		return nil
	}
	fmt.Printf("renamed checkpoint %s to %q\n", identifier, label)
	return nil
}

func runCheckpointRemove(wanted string) error {
	store, unlock, err := openLockedCheckpointStore()
	if err != nil {
		return err
	}
	defer unlock()
	identifier, err := store.Resolve(wanted)
	if err != nil {
		return err
	}
	if err := store.Remove(identifier); err != nil {
		return err
	}
	fmt.Printf("removed checkpoint %s\n", identifier)
	return nil
}

func runCheckpointPrune() error {
	store, unlock, err := openLockedCheckpointStore()
	if err != nil {
		return err
	}
	defer unlock()
	removed, reclaimed, err := store.Prune()
	if err != nil {
		return err
	}
	fmt.Printf("removed %d stored object(s), %dKB\n", removed, reclaimed/1024)
	return nil
}
