package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
	var restoreGit bool
	var pruneRefs bool
	command := &cobra.Command{
		Use:   "restore <id> [path...]",
		Short: "restore the tree (or specific paths) to a checkpoint",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointRestore(
				arguments[0], arguments[1:], restoreGit, pruneRefs)
		},
	}
	command.Flags().BoolVar(&restoreGit, "git", false,
		"also restore recorded git refs and HEAD")
	command.Flags().BoolVar(&pruneRefs, "prune-refs", false,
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
	var restoreGit bool
	var pruneRefs bool
	command := &cobra.Command{
		Use:   "back",
		Short: "restore the previous checkpoint",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointStep(-1, restoreGit, pruneRefs)
		},
	}
	command.Flags().BoolVar(&restoreGit, "git", false,
		"also restore recorded git refs and HEAD")
	command.Flags().BoolVar(&pruneRefs, "prune-refs", false,
		"with --git, delete local branches and tags created after the checkpoint")
	return command
}

func newCheckpointForwardCommand() *cobra.Command {
	var restoreGit bool
	var pruneRefs bool
	command := &cobra.Command{
		Use:   "forward",
		Short: "restore the next checkpoint",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runCheckpointStep(1, restoreGit, pruneRefs)
		},
	}
	command.Flags().BoolVar(&restoreGit, "git", false,
		"also restore recorded git refs and HEAD")
	command.Flags().BoolVar(&pruneRefs, "prune-refs", false,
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

func parseDiffArguments(
	store *checkpoint.Store, arguments []string, dashIndex int,
) (fromWanted, toWanted string, paths []string, err error) {
	var rawPaths []string
	if dashIndex >= 0 {
		idArgs := arguments[:dashIndex]
		rawPaths = arguments[dashIndex:]
		if len(idArgs) > 2 {
			return "", "", nil, fmt.Errorf(
				"diff accepts at most two checkpoint IDs before `--`")
		}
		if len(idArgs) >= 1 {
			fromWanted = idArgs[0]
		}
		if len(idArgs) == 2 {
			toWanted = idArgs[1]
		}
	} else {
		index := 0
		for index < len(arguments) && index < 2 && isCheckpointNumberToken(arguments[index]) {
			if index == 0 {
				fromWanted = arguments[index]
			} else {
				toWanted = arguments[index]
			}
			index++
		}
		remaining := arguments[index:]
		if index == 0 && len(remaining) == 1 && !looksLikeProjectPath(store, remaining[0]) {
			fromWanted = remaining[0]
		} else {
			rawPaths = remaining
		}
	}

	if len(rawPaths) > 0 {
		paths = make([]string, 0, len(rawPaths))
		for _, pathArg := range rawPaths {
			relative, relErr := store.RelativePath(pathArg)
			if relErr != nil {
				return "", "", nil, relErr
			}
			paths = append(paths, relative)
		}
	}
	return fromWanted, toWanted, paths, nil
}

func isCheckpointNumberToken(token string) bool {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return false
	}
	number, err := strconv.Atoi(trimmed)
	return err == nil && number >= 0
}

func looksLikeProjectPath(store *checkpoint.Store, argument string) bool {
	if strings.ContainsAny(argument, "/\\.") {
		return true
	}
	relative, err := store.RelativePath(argument)
	if err != nil {
		return false
	}
	if _, err := os.Lstat(filepath.Join(store.Project, filepath.FromSlash(relative))); err == nil {
		return true
	}
	if headID, err := store.DiffTarget(""); err == nil {
		if manifest, mErr := store.Manifest(headID); mErr == nil {
			for _, entry := range manifest {
				if entry.Path == relative || strings.HasPrefix(entry.Path, relative+"/") {
					return true
				}
			}
		}
	}
	return false
}

func runCheckpointDiff(arguments []string, dashIndex int, full bool) error {
	current, store, err := openCheckpointSession()
	if err != nil {
		return err
	}
	diffTool := config.ResolveDiffTool(current.Overrides, current.Global)
	pager := config.ResolvePager(current.Overrides, current.Global,
		os.LookupEnv)
	paging := diffTool == "" && pager != "" && ui.StdoutIsTerminal()
	if diffTool != "" {
		err = requireCheckpointCommand(diffTool, "the checkpoint diff tool")
	} else if paging {
		err = requireCheckpointCommand(pager, "the checkpoint pager")
	}
	if err != nil {
		return err
	}

	fromWanted, toWanted, paths, err := parseDiffArguments(store, arguments, dashIndex)
	if err != nil {
		return err
	}

	var identifier, targetID string
	var changes checkpoint.Changes
	var skipped []checkpoint.Skipped
	var gitChanges []checkpoint.GitChange

	if toWanted != "" {
		identifier, targetID, changes, _, _, err = store.DiffBetween(fromWanted, toWanted)
		if err != nil {
			return err
		}
		if len(paths) == 0 {
			gitChanges, _ = store.GitDiffBetween(identifier, targetID)
		}
	} else {
		identifier, err = store.DiffTarget(fromWanted)
		if err != nil {
			return err
		}
		changes, _, _, skipped, err = store.Diff(identifier)
		if err != nil {
			return err
		}
		if len(paths) == 0 {
			gitChanges, _ = store.GitDiff(identifier)
		}
	}
	changes = checkpoint.FilterChanges(changes, paths)
	reportCheckpointSkips(skipped)

	scopeText := fmt.Sprintf("since checkpoint %s", identifier)
	if targetID != "" {
		scopeText = fmt.Sprintf("between checkpoint %s and checkpoint %s",
			identifier, targetID)
	}

	if changes.Empty() && len(gitChanges) == 0 {
		// Stdout is for the diff tool only, so this message goes to stderr.
		if diffTool != "" {
			fmt.Fprintf(os.Stderr, "no changes %s\n", scopeText)
			return nil
		}
		fmt.Printf("no changes %s\n", scopeText)
		return nil
	}
	if changes.Empty() {
		destination := os.Stdout
		if diffTool != "" {
			destination = os.Stderr
		}
		fmt.Fprintf(destination, "no tree changes %s; git refs changed:\n",
			scopeText)
		for _, change := range gitChanges {
			fmt.Fprintf(destination, "  git: %s\n", checkpoint.FormatGitChange(change))
		}
		return ui.Exit(1, "")
	}

	if diffTool != "" {
		for _, change := range gitChanges {
			fmt.Fprintf(os.Stderr, "git: %s\n", checkpoint.FormatGitChange(change))
		}
		if err := renderCheckpointDiffThroughTool(
			diffTool, store, identifier, targetID, changes); err != nil {
			return err
		}
		return ui.Exit(1, "")
	}

	var report bytes.Buffer
	if err := checkpoint.WriteReport(&report, store, identifier, changes,
		checkpoint.ReportOptions{
			Full:       full || paging,
			TargetID:   targetID,
			GitChanges: gitChanges,
		}); err != nil {
		return err
	}
	if err := showCheckpointReport(report.Bytes(), pager, paging); err != nil {
		return err
	}
	return ui.Exit(1, "")
}

func renderCheckpointDiffThroughTool(commandLine string,
	store *checkpoint.Store, identifier, targetID string,
	changes checkpoint.Changes) error {
	command := exec.Command("sh", "-c", commandLine)
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	input, err := command.StdinPipe()
	if err != nil {
		return fmt.Errorf("cannot run `%s`: %w", commandLine, err)
	}
	if err := command.Start(); err != nil {
		return fmt.Errorf("cannot run `%s`: %w", commandLine, err)
	}
	// A tool with a pager stops reading when the user quits it, so broken-pipe
	// write errors are ignored.
	writeErr := checkpoint.WriteUnifiedBetween(
		input, os.Stderr, store, identifier, targetID, changes)
	_ = input.Close()
	waitErr := command.Wait()
	if waitErr != nil && !isBrokenPipeExit(waitErr) {
		return fmt.Errorf("`%s` failed: %w", commandLine, waitErr)
	}
	if writeErr != nil && !errors.Is(writeErr, syscall.EPIPE) {
		return writeErr
	}
	return nil
}

func showCheckpointReport(report []byte, pager string, paging bool) error {
	if paging && bytes.Count(report, []byte("\n")) >= terminalRows() {
		return pipeThroughCommand(pager, bytes.NewReader(report))
	}
	_, err := os.Stdout.Write(report)
	return err
}

func terminalRows() int {
	rows, _ := ui.TerminalSize()
	return rows
}

func requireCheckpointCommand(commandLine, setting string) error {
	program := strings.Fields(commandLine)
	if len(program) == 0 {
		return nil
	}
	if _, err := exec.LookPath(program[0]); err != nil {
		return fmt.Errorf("cannot use %s `%s` because %s is not on PATH",
			setting, commandLine, program[0])
	}
	return nil
}

func reportCheckpointSkips(skipped []checkpoint.Skipped) {
	for _, entry := range skipped {
		ui.Warn("%s is not in the checkpoint: %s", entry.Path, entry.Reason)
	}
}

func runCheckpointRestore(
	wanted string, paths []string, restoreGit, pruneRefs bool,
) error {
	current, store, unlock, err := openLockedCheckpointSession()
	if err != nil {
		return err
	}
	defer unlock()
	identifier, err := store.Resolve(wanted)
	if err != nil {
		return err
	}
	limited := make([]string, 0, len(paths))
	for _, pathArg := range paths {
		relative, relErr := store.RelativePath(pathArg)
		if relErr != nil {
			return relErr
		}
		limited = append(limited, relative)
	}
	result, restoreErr := store.RestoreWithOptions(identifier,
		checkpoint.RestoreOptions{
			Git:          restoreGit,
			PruneRefs:    pruneRefs,
			Paths:        limited,
			MaxAutomatic: resolveMaxAutoCheckpoints(current),
		})
	if result.Automatic != "" {
		fmt.Printf("current tree recorded as checkpoint %s\n",
			result.Automatic)
	}
	if restoreErr != nil {
		return restoreErr
	}
	printCheckpointRestore(identifier, result)
	return nil
}

func runCheckpointStep(direction int, restoreGit, pruneRefs bool) error {
	_, store, unlock, err := openLockedCheckpointSession()
	if err != nil {
		return err
	}
	defer unlock()
	identifier, err := store.Step(direction)
	if err != nil {
		return err
	}
	result, err := store.RestoreWithoutAutomaticWithOptions(identifier,
		checkpoint.RestoreOptions{
			Git:       restoreGit,
			PruneRefs: pruneRefs,
		})
	if err != nil {
		return err
	}
	printCheckpointRestore(identifier, result)
	return nil
}

func printCheckpointRestore(identifier string,
	result checkpoint.RestoreResult) {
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
