package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

func (a *app) addSessionCommands(root *cobra.Command) {
	root.AddCommand(a.newShellCommand(), a.newRunCommand())
}

func (a *app) newShellCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "shell",
		Short: "open a login shell in this project's box",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runShell(command, boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func (a *app) newRunCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "run <command...>",
		Short: "run a command in this project's box",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runRun(command, boxArgument, arguments)
		},
	}
	command.Flags().SetInterspersed(false)
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

// runRootFallback treats an unknown first argument as an inmate name.
func (a *app) runRootFallback(
	command *cobra.Command, arguments []string, rootBox string,
) error {
	if len(arguments) == 0 {
		return command.Help()
	}
	name, boxArgument, yolo, err := parseInmateSessionArgs(arguments, rootBox)
	if err != nil {
		return err
	}
	return a.runInmateSession(command, name, boxArgument, yolo)
}

func parseInmateSessionArgs(
	arguments []string, defaultBox string,
) (name, boxArgument string, yolo bool, err error) {
	name = arguments[0]
	boxArgument = defaultBox
	for index := 1; index < len(arguments); index++ {
		argument := arguments[index]
		switch {
		case argument == "--yolo":
			yolo = true
		case argument == "--box":
			if index+1 >= len(arguments) ||
				strings.TrimSpace(arguments[index+1]) == "" {
				return "", "", false, fmt.Errorf(
					"flag --box needs a box name, slug, or project id")
			}
			index++
			boxArgument = arguments[index]
		case strings.HasPrefix(argument, "--box="):
			value := strings.TrimPrefix(argument, "--box=")
			if strings.TrimSpace(value) == "" {
				return "", "", false, fmt.Errorf(
					"flag --box needs a box name, slug, or project id")
			}
			boxArgument = value
		default:
			return "", "", false, fmt.Errorf(
				"unexpected argument %q. A session takes only `--box` and `--yolo`",
				argument)
		}
	}
	return name, boxArgument, yolo, nil
}

func (a *app) runShell(command *cobra.Command, boxArgument string) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := a.openSession(command, boxArgument)
	if err != nil {
		return err
	}
	return current.RunShell(ctx)
}

func (a *app) runRun(
	command *cobra.Command, boxArgument string, arguments []string,
) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := a.openSession(command, boxArgument)
	if err != nil {
		return err
	}
	return current.RunCommand(ctx, arguments)
}

func (a *app) runInmateSession(
	command *cobra.Command, name, boxArgument string, yolo bool,
) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := a.openSession(command, boxArgument)
	if err != nil {
		return err
	}
	return current.RunInmate(ctx, name, yolo)
}
