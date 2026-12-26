package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"prison/internal/ui"
	"prison/internal/verify"
)

func (a *app) addVerifyCommand(root *cobra.Command) {
	var boxArgument string
	command := &cobra.Command{
		Use:   "verify",
		Short: "make sure that this box is isolated",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runVerify(command, boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	root.AddCommand(command)
}

func (a *app) runVerify(command *cobra.Command, boxArgument string) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := a.openSession(command, boxArgument)
	if err != nil {
		return err
	}
	if err := current.Isolator.Require(ctx); err != nil {
		return err
	}
	if err := current.RequireRunning(ctx); err != nil {
		return err
	}
	console := current.Console()
	out := console.OutWriter()
	console.Progress("testing %s", current.BoxName)

	report := verify.Run(ctx, current, func(entry verify.Result) {
		fmt.Fprintf(out, "  %s  %-20s %s\n",
			entry.Outcome, entry.Property, entry.Detail)
	})

	fmt.Fprintln(out)
	if report.Failures == 0 {
		console.Progress("the box is isolated")
		return nil
	}
	return ui.Exit(1, "%d isolation tests failed", report.Failures)
}
