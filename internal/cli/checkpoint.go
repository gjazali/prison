package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"prison/internal/checkpoint"
	"prison/internal/session"
	"prison/internal/ui"
)

const checkpointSubcommands = "take, list, diff, merge, pick, restore, " +
	"back, forward, rename, remove, or prune"

func (a *app) addCheckpointCommands(root *cobra.Command) {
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
			return a.runCheckpointTake(command, "", false)
		},
	}
	group.AddCommand(
		a.newCheckpointTakeCommand(),
		a.newCheckpointListCommand(),
		a.newCheckpointDiffCommand(),
		a.newCheckpointRestoreCommand(),
		a.newCheckpointMergeCommand(),
		a.newCheckpointPickCommand(),
		a.newCheckpointBackCommand(),
		a.newCheckpointForwardCommand(),
		a.newCheckpointRenameCommand(),
		a.newCheckpointRemoveCommand(),
		a.newCheckpointPruneCommand(),
	)
	root.AddCommand(group)
}

func (a *app) newCheckpointTakeCommand() *cobra.Command {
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
			return a.runCheckpointTake(command, note, allowEmpty)
		},
	}
	command.Flags().StringVar(&label, "label", "", "checkpoint label")
	command.Flags().BoolVar(&allowEmpty, "allow-empty", false,
		"record a checkpoint even when nothing changed since HEAD")
	return command
}

func (a *app) newCheckpointListCommand() *cobra.Command {
	var manualOnly bool
	command := &cobra.Command{
		Use:   "list",
		Short: "list the checkpoints",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runCheckpointList(command, manualOnly)
		},
	}
	command.Flags().BoolVar(&manualOnly, "manual", false,
		"hide automatic checkpoints")
	return command
}

func (a *app) newCheckpointDiffCommand() *cobra.Command {
	var full bool
	command := &cobra.Command{
		Use:   "diff [id] [to-id] [-- path...]",
		Short: "show changes since a checkpoint or between two checkpoints",
		Args:  cobra.ArbitraryArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runCheckpointDiff(
				command, arguments, command.ArgsLenAtDash(), full)
		},
	}
	command.Flags().BoolVar(&full, "full", false,
		"print full diffs with no line limits")
	return command
}

func (a *app) newCheckpointRestoreCommand() *cobra.Command {
	var options checkpoint.RestoreOptions
	command := &cobra.Command{
		Use:   "restore <id> [path...]",
		Short: "restore the tree (or specific paths) to a checkpoint",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			options.Paths = arguments[1:]
			return a.runCheckpointRestore(command, arguments[0], options)
		},
	}
	command.Flags().BoolVar(&options.Git, "git", false,
		"also restore recorded git refs and HEAD")
	command.Flags().BoolVar(&options.PruneRefs, "prune-refs", false,
		"with --git, delete local branches and tags created after the checkpoint")
	return command
}

func (a *app) newCheckpointMergeCommand() *cobra.Command {
	var base string
	var dryRun bool
	command := &cobra.Command{
		Use:   "merge <id>",
		Short: "merge the tree with a checkpoint",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runCheckpointMerge(command, arguments[0], base, dryRun)
		},
	}
	command.Flags().StringVar(&base, "base", "", "common base checkpoint")
	command.Flags().BoolVar(&dryRun, "dry-run", false,
		"show the result but write no files")
	return command
}

func (a *app) newCheckpointPickCommand() *cobra.Command {
	var from string
	var dryRun bool
	command := &cobra.Command{
		Use:   "pick <id> [path...]",
		Short: "apply the changes of one checkpoint to the tree",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runCheckpointPick(
				command, arguments[0], from, arguments[1:], dryRun)
		},
	}
	command.Flags().StringVar(&from, "from", "",
		"checkpoint to compare against")
	command.Flags().BoolVar(&dryRun, "dry-run", false,
		"show the result but write no files")
	return command
}

func (a *app) newCheckpointBackCommand() *cobra.Command {
	var options checkpoint.RestoreOptions
	command := &cobra.Command{
		Use:   "back",
		Short: "restore the previous checkpoint",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runCheckpointStep(command, -1, options)
		},
	}
	command.Flags().BoolVar(&options.Git, "git", false,
		"also restore recorded git refs and HEAD")
	command.Flags().BoolVar(&options.PruneRefs, "prune-refs", false,
		"with --git, delete local branches and tags created after the checkpoint")
	return command
}

func (a *app) newCheckpointForwardCommand() *cobra.Command {
	var options checkpoint.RestoreOptions
	command := &cobra.Command{
		Use:   "forward",
		Short: "restore the next checkpoint",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runCheckpointStep(command, 1, options)
		},
	}
	command.Flags().BoolVar(&options.Git, "git", false,
		"also restore recorded git refs and HEAD")
	command.Flags().BoolVar(&options.PruneRefs, "prune-refs", false,
		"with --git, delete local branches and tags created after the checkpoint")
	return command
}

func (a *app) newCheckpointRenameCommand() *cobra.Command {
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
			return a.runCheckpointRename(command, arguments[0], label)
		},
	}
	command.Flags().BoolVar(&clearLabel, "clear", false,
		"remove the checkpoint's label")
	return command
}

func (a *app) newCheckpointRemoveCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <id>",
		Short: "remove a checkpoint",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runCheckpointRemove(command, arguments[0])
		},
	}
}

func (a *app) newCheckpointPruneCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "prune",
		Short: "delete unused stored data",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runCheckpointPrune(command)
		},
	}
}

func (a *app) openCheckpointSession(
	command *cobra.Command,
) (*session.Session, *checkpoint.Store, error) {
	current, err := a.openSession(command, "")
	if err != nil {
		return nil, nil, err
	}
	current.WarnAboutUntrustedConfiguration()
	store, err := current.OpenCheckpointStore()
	if err != nil {
		return nil, nil, err
	}
	return current, store, nil
}

func (a *app) openLockedCheckpointSession(
	command *cobra.Command,
) (*session.Session, *checkpoint.Store, func(), error) {
	current, store, err := a.openCheckpointSession(command)
	if err != nil {
		return nil, nil, nil, err
	}
	unlock, err := store.Lock()
	if err != nil {
		return nil, nil, nil, err
	}
	return current, store, unlock, nil
}

func (a *app) runCheckpointTake(
	command *cobra.Command, label string, allowEmpty bool,
) error {
	current, store, unlock, err := a.openLockedCheckpointSession(command)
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

	progress := current.NewCheckpointProgress()
	defer progress.Finish()
	recorded, created, err := store.TakeWithOptions(label, checkpoint.TakeOptions{
		IfChanged:    ifChanged,
		MaxAutomatic: current.MaxAutoCheckpoints(),
		OnProgress:   progress.Update,
	})
	progress.Finish()
	if err != nil {
		return err
	}
	current.ReportCheckpointSkips(recorded.Skipped)
	current.ReportCheckpointWarnings(recorded.Warnings)
	out := current.Console().OutWriter()
	if !created {
		fmt.Fprintf(out, "no changes since checkpoint %s\n", recorded.ID)
		return nil
	}
	fmt.Fprintf(out, "checkpoint %s recorded, %d entries\n",
		recorded.ID, recorded.Entries)
	return nil
}

func (a *app) runCheckpointList(
	command *cobra.Command, manualOnly bool,
) error {
	current, store, err := a.openCheckpointSession(command)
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
	out := current.Console().OutWriter()
	if len(recorded) == 0 {
		fmt.Fprintln(out, "no checkpoints")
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
		fmt.Fprintln(out, strings.TrimRight(row, " "))
	}
	return nil
}

func (a *app) runCheckpointRestore(
	command *cobra.Command, wanted string, options checkpoint.RestoreOptions,
) error {
	current, store, unlock, err := a.openLockedCheckpointSession(command)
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
	options.MaxAutomatic = current.MaxAutoCheckpoints()
	progress := current.NewCheckpointProgress()
	defer progress.Finish()
	options.OnProgress = progress.Update
	result, restoreErr := store.RestoreWithOptions(identifier, options)
	progress.Finish()
	out := current.Console().OutWriter()
	if result.Automatic != "" {
		fmt.Fprintf(out, "current tree recorded as checkpoint %s\n",
			result.Automatic)
	}
	if restoreErr != nil {
		current.ReportCheckpointWarnings(result.Warnings)
		return restoreErr
	}
	printCheckpointRestore(current, identifier, result)
	return nil
}

func (a *app) runCheckpointStep(
	command *cobra.Command, direction int, options checkpoint.RestoreOptions,
) error {
	current, store, unlock, err := a.openLockedCheckpointSession(command)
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
		current.ReportCheckpointWarnings(result.Warnings)
		return err
	}
	printCheckpointRestore(current, identifier, result)
	return nil
}

func printCheckpointRestore(
	current *session.Session, identifier string,
	result checkpoint.RestoreResult,
) {
	console := current.Console()
	out := console.OutWriter()
	current.ReportCheckpointWarnings(result.Warnings)
	for _, unmatched := range result.Unmatched {
		console.Warn("checkpoint %s and the working tree have no path %s",
			identifier, unmatched)
	}
	fmt.Fprintf(out,
		"restored checkpoint %s: %d entries in place, %d removed\n",
		identifier, result.Written, result.Removed)
	if result.Git != nil {
		parts := []string{
			fmt.Sprintf("%d ref(s) updated", result.Git.RestoredRefs),
		}
		if result.Git.HeadChanged {
			parts = append(parts, "HEAD restored")
		}
		if result.Git.ObjectsRestored > 0 {
			parts = append(parts, fmt.Sprintf("%d archived object(s) recovered",
				result.Git.ObjectsRestored))
		}
		fmt.Fprintf(out, "restored git state: %s\n", strings.Join(parts, ", "))
		if len(result.Git.KeptNewRefs) > 0 {
			fmt.Fprintf(out, "kept newer git ref(s): %s\n",
				strings.Join(result.Git.KeptNewRefs, ", "))
		}
		if len(result.Git.PrunedRefs) > 0 {
			fmt.Fprintf(out, "pruned newer git ref(s): %s\n",
				strings.Join(result.Git.PrunedRefs, ", "))
		}
	} else if len(result.GitDrift) > 0 {
		console.Warn(
			"git HEAD or refs differ from checkpoint %s (%d change(s)); "+
				"pass `--git` to also restore git state",
			identifier, len(result.GitDrift))
	}
}

func (a *app) runCheckpointMerge(
	command *cobra.Command, wanted, base string, dryRun bool,
) error {
	current, store, unlock, err := a.openLockedCheckpointSession(command)
	if err != nil {
		return err
	}
	defer unlock()
	progress := current.NewCheckpointProgress()
	defer progress.Finish()
	result, err := store.Merge(wanted, checkpoint.MergeOptions{
		BaseID:       base,
		DryRun:       dryRun,
		MaxAutomatic: current.MaxAutoCheckpoints(),
		OnProgress:   progress.Update,
	})
	progress.Finish()
	current.ReportCheckpointWarnings(result.Warnings)
	if err != nil {
		return err
	}
	if err := checkpoint.WriteMergeReport(
		current.Console().OutWriter(), result, result.BaseID,
		result.TheirsID, dryRun); err != nil {
		return err
	}
	if result.Conflicted > 0 {
		return ui.Exit(1, "")
	}
	return nil
}

func (a *app) runCheckpointPick(
	command *cobra.Command,
	wanted, from string,
	paths []string,
	dryRun bool,
) error {
	current, store, unlock, err := a.openLockedCheckpointSession(command)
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
	progress := current.NewCheckpointProgress()
	defer progress.Finish()
	result, err := store.Pick(wanted, checkpoint.PickOptions{
		From:         from,
		Paths:        limited,
		DryRun:       dryRun,
		MaxAutomatic: current.MaxAutoCheckpoints(),
		OnProgress:   progress.Update,
	})
	progress.Finish()
	current.ReportCheckpointWarnings(result.Warnings)
	if err != nil {
		return err
	}
	if err := checkpoint.WritePickReport(
		current.Console().OutWriter(), result, dryRun); err != nil {
		return err
	}
	if result.Conflicted > 0 {
		return ui.Exit(1, "")
	}
	return nil
}

func (a *app) runCheckpointRename(
	command *cobra.Command, wanted, label string,
) error {
	current, store, unlock, err := a.openLockedCheckpointSession(command)
	if err != nil {
		return err
	}
	defer unlock()
	identifier, err := store.Rename(wanted, label)
	if err != nil {
		return err
	}
	out := current.Console().OutWriter()
	if label == "" {
		fmt.Fprintf(out, "cleared label of checkpoint %s\n", identifier)
		return nil
	}
	fmt.Fprintf(out, "renamed checkpoint %s to %q\n", identifier, label)
	return nil
}

func (a *app) runCheckpointRemove(
	command *cobra.Command, wanted string,
) error {
	current, store, unlock, err := a.openLockedCheckpointSession(command)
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
	fmt.Fprintf(current.Console().OutWriter(),
		"removed checkpoint %s\n", identifier)
	return nil
}

func (a *app) runCheckpointPrune(command *cobra.Command) error {
	current, store, unlock, err := a.openLockedCheckpointSession(command)
	if err != nil {
		return err
	}
	defer unlock()
	removed, reclaimed, err := store.Prune()
	if err != nil {
		return err
	}
	fmt.Fprintf(current.Console().OutWriter(),
		"removed %d stored object(s), %dKB\n", removed, reclaimed/1024)
	return nil
}
