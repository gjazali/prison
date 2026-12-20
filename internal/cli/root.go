// Package cli defines the prison command tree. Each file adds one
// command group to the root.
package cli

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"prison/internal/ui"
)

// Version is set by the build through `-ldflags`.
var Version = "dev"

func newRootCommand() *cobra.Command {
	root, _ := newRootCommandWithPassphrases()
	return root
}

func newRootCommandWithPassphrases() (*cobra.Command, *passphraseSource) {
	passphrases := newPassphraseSource()
	var boxArgument string
	root := &cobra.Command{
		Use:           "prison",
		Short:         "run tools in a per-project isolated box",
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.ArbitraryArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runRootFallback(command, arguments, boxArgument)
		},
		// Prison documents only its own commands, so it has no completion command.
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
	}
	root.Flags().SetInterspersed(false)
	root.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	for _, add := range commandGroups {
		add(root)
	}
	for _, add := range passphraseGroups {
		add(root, passphrases)
	}
	return root, passphrases
}

var (
	commandGroups    []func(*cobra.Command)
	passphraseGroups []func(*cobra.Command, *passphraseSource)
)

func registerGroup(add func(*cobra.Command)) {
	commandGroups = append(commandGroups, add)
}

func registerPassphraseGroup(add func(*cobra.Command, *passphraseSource)) {
	passphraseGroups = append(passphraseGroups, add)
}

func Execute(arguments []string) int {
	root := newRootCommand()
	root.SetArgs(arguments)
	err := root.Execute()
	if err == nil {
		return 0
	}
	var exit *ui.ExitError
	if errors.As(err, &exit) {
		if exit.Message != "" {
			fmt.Fprintln(os.Stderr, "error:", exit.Message)
		}
		return exit.Status
	}
	fmt.Fprintln(os.Stderr, "error:", err)
	return 1
}
