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

	"github.com/spf13/cobra"

	"prison/internal/checkpoint"
	"prison/internal/config"
	"prison/internal/ui"
)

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
		for index < len(arguments) && index < 2 &&
			isCheckpointNumberToken(arguments[index]) {
			if index == 0 {
				fromWanted = arguments[index]
			} else {
				toWanted = arguments[index]
			}
			index++
		}
		remaining := arguments[index:]
		if index == 0 && len(remaining) == 1 &&
			!looksLikeProjectPath(store, remaining[0]) {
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
	fullPath := filepath.Join(store.Project, filepath.FromSlash(relative))
	if _, err := os.Lstat(fullPath); err == nil {
		return true
	}
	if headID, err := store.DiffTarget(""); err == nil {
		if manifest, mErr := store.Manifest(headID); mErr == nil {
			for _, entry := range manifest {
				if entry.Path == relative ||
					strings.HasPrefix(entry.Path, relative+"/") {
					return true
				}
			}
		}
	}
	return false
}

func (a *app) runCheckpointDiff(
	command *cobra.Command, arguments []string, dashIndex int, full bool,
) error {
	current, store, err := a.openCheckpointSession(command)
	if err != nil {
		return err
	}
	console := current.Console()
	out := console.OutWriter()
	errOut := console.ErrWriter()
	diffTool := config.ResolveDiffTool(current.Overrides, current.Global)
	pager := config.ResolvePager(
		current.Overrides, current.Global, current.LookupEnvVar)
	paging := diffTool == "" && pager != "" && console.StdoutIsTerminal()
	if diffTool != "" {
		err = requireCheckpointCommand(diffTool, "the checkpoint diff tool")
	} else if paging {
		err = requireCheckpointCommand(pager, "the checkpoint pager")
	}
	if err != nil {
		return err
	}

	fromWanted, toWanted, paths, err := parseDiffArguments(
		store, arguments, dashIndex)
	if err != nil {
		return err
	}

	var identifier, targetID string
	var changes checkpoint.Changes
	var skipped []checkpoint.Skipped
	var gitChanges []checkpoint.GitChange

	if toWanted != "" {
		identifier, targetID, changes, _, _, err = store.DiffBetween(
			fromWanted, toWanted)
		if err != nil {
			return err
		}
		if len(paths) == 0 {
			var gitErr error
			gitChanges, gitErr = store.GitDiffBetween(identifier, targetID)
			if gitErr != nil {
				console.Warn("cannot inspect git state: %v", gitErr)
			}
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
			var gitErr error
			gitChanges, gitErr = store.GitDiff(identifier)
			if gitErr != nil {
				console.Warn("cannot inspect git state: %v", gitErr)
			}
		}
	}
	changes = checkpoint.FilterChanges(changes, paths)
	current.ReportCheckpointSkips(skipped)

	scopeText := fmt.Sprintf("since checkpoint %s", identifier)
	if targetID != "" {
		scopeText = fmt.Sprintf("between checkpoint %s and checkpoint %s",
			identifier, targetID)
	}

	if changes.Empty() && len(gitChanges) == 0 {
		// Stdout is for the diff tool only, so this message goes to stderr.
		if diffTool != "" {
			fmt.Fprintf(errOut, "no changes %s\n", scopeText)
			return nil
		}
		fmt.Fprintf(out, "no changes %s\n", scopeText)
		return nil
	}
	if changes.Empty() {
		destination := out
		if diffTool != "" {
			destination = errOut
		}
		fmt.Fprintf(destination, "no tree changes %s; git refs changed:\n",
			scopeText)
		for _, change := range gitChanges {
			fmt.Fprintf(destination, "  git: %s\n",
				checkpoint.FormatGitChange(change))
		}
		return ui.Exit(1, "")
	}

	if diffTool != "" {
		for _, change := range gitChanges {
			fmt.Fprintf(errOut, "git: %s\n",
				checkpoint.FormatGitChange(change))
		}
		if err := renderCheckpointDiffThroughTool(
			console, diffTool, store, identifier, targetID, changes); err != nil {
			return err
		}
		return ui.Exit(1, "")
	}

	var report bytes.Buffer
	summary, err := checkpoint.WriteReport(&report, store, identifier, changes,
		checkpoint.ReportOptions{
			Full:       full || paging,
			TargetID:   targetID,
			GitChanges: gitChanges,
		})
	if err != nil {
		return err
	}
	writeCheckpointReportHints(&report, targetID, summary.Withheld)
	if err := showCheckpointReport(
		console, report.Bytes(), pager, paging); err != nil {
		return err
	}
	return ui.Exit(1, "")
}

func writeCheckpointReportHints(
	destination *bytes.Buffer, targetID string, withheld int,
) {
	if withheld > 0 {
		fmt.Fprintln(destination,
			"Run `prison checkpoint diff --full` to see all changes.")
	}
	if targetID == "" {
		fmt.Fprintln(destination)
		fmt.Fprintln(destination,
			"Run `prison checkpoint` to save these changes.")
	}
}

func renderCheckpointDiffThroughTool(
	console *ui.Console,
	commandLine string,
	store *checkpoint.Store,
	identifier, targetID string,
	changes checkpoint.Changes,
) error {
	command := exec.Command("sh", "-c", commandLine)
	command.Stdout = console.OutWriter()
	command.Stderr = console.ErrWriter()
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
		input, console.ErrWriter(), store, identifier, targetID, changes)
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

func showCheckpointReport(
	console *ui.Console, report []byte, pager string, paging bool,
) error {
	rows, _ := console.TerminalSize()
	if paging && bytes.Count(report, []byte("\n")) >= rows {
		return pipeThroughConsole(console, pager, bytes.NewReader(report))
	}
	_, err := console.OutWriter().Write(report)
	return err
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
