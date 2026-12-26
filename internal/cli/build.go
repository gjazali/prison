package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

func (a *app) addBuildCommand(root *cobra.Command) {
	root.AddCommand(&cobra.Command{
		Use:   "build",
		Short: "build this project's image chain",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runBuild(command)
		},
	})
}

func (a *app) runBuild(command *cobra.Command) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := a.openSession(command, "")
	if err != nil {
		return err
	}
	if current.Overrides.Image != "" {
		return fmt.Errorf("PRISON_IMAGE is set to %s. Unset it to build",
			current.Overrides.Image)
	}
	if err := current.Isolator.Require(ctx); err != nil {
		return err
	}
	current.WarnAboutUntrustedConfiguration()
	tag, err := current.BuildImage(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(current.Console().OutWriter(), "%s\n", tag)
	return nil
}
