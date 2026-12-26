package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"prison/internal/config"
	"prison/internal/session"
	"prison/internal/textdiff"
	"prison/internal/ui"
)

const (
	trustedConfigLabel = "prison.toml (trusted)"
	currentConfigLabel = "prison.toml (now)"
)

var errNoDifference = errors.New("the files are the same")

func resolveDiffTool(
	console *ui.Console, overrides *config.Overrides, global *config.Global,
) string {
	diffTool := config.ResolveDiffTool(overrides, global)
	program := strings.Fields(diffTool)
	if len(program) == 0 {
		return ""
	}
	if _, err := exec.LookPath(program[0]); err != nil {
		console.Warn("cannot use the diff tool `%s` because %s is not on PATH",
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
	unified := textdiff.Unified(
		beforeLines, afterLines, beforeLabel, afterLabel, 3, true)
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

func showProposedConfig(
	console *ui.Console, environment *session.Environment,
	existing, proposed []byte, existed bool,
) {
	renderProposedConfig(
		console, environment, existing, proposed, existed,
		console.StdoutIsTerminal())
}

func renderProposedConfig(
	console *ui.Console, environment *session.Environment,
	existing, proposed []byte, existed, allowDiffTool bool,
) {
	out := console.OutWriter()
	diffText := formatProposedConfigDiff(existing, proposed, existed)
	if allowDiffTool {
		diffTool := resolveDiffTool(
			console, environment.Overrides, environment.Global)
		if diffTool != "" {
			if !existed {
				fmt.Fprintln(out, "\nproposed prison.toml:")
			} else {
				fmt.Fprintln(out)
			}
			err := pipeThroughConsole(
				console, diffTool, strings.NewReader(diffText))
			if err == nil {
				fmt.Fprintln(out)
				return
			}
			console.Warn("%v", err)
		}
	}
	if !existed {
		fmt.Fprintf(out, "\nproposed prison.toml:\n%s\n",
			ui.Indent(string(proposed), "  "))
		return
	}
	fmt.Fprintf(out, "\n%s\n", diffText)
}

func formatProposedConfigDiff(existing, proposed []byte, existed bool) string {
	beforeLabel := "/dev/null"
	afterLabel := session.ProjectConfigFileName
	var beforeLines []string
	if existed {
		beforeLabel = "prison.toml (current)"
		afterLabel = "prison.toml (proposed)"
		beforeLines = textdiff.SplitLines(string(existing))
	}
	afterLines := textdiff.SplitLines(string(proposed))
	unified := textdiff.Unified(
		beforeLines, afterLines, beforeLabel, afterLabel, 3, true)
	if len(unified) == 0 {
		return ""
	}
	return strings.Join(unified, "\n") + "\n"
}

func reportTrustedConfiguration(console *ui.Console, live bool) {
	if live {
		console.Progress("trusted prison.toml (applied live to running " +
			"broker; run `prison up` if box or setup settings changed)")
		return
	}
	console.Progress("trusted prison.toml. Run `prison up` to apply it")
}
