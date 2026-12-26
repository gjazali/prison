// Package cli defines the prison command tree.
package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"prison"
	"prison/internal/session"
	"prison/internal/ui"
)

// Version is set by the build through `-ldflags`.
var Version = "dev"

type EnvironmentFactory func(console *ui.Console) (*session.Environment, error)

type Config struct {
	Version            string
	Console            *ui.Console
	EnvironmentFactory EnvironmentFactory
}

type app struct {
	version     string
	console     *ui.Console
	loadEnv     EnvironmentFactory
	passphrases *passphraseSource
}

func newApp(cfg Config) *app {
	version := cfg.Version
	if version == "" {
		version = Version
	}
	loadEnv := cfg.EnvironmentFactory
	if loadEnv == nil {
		loadEnv = func(console *ui.Console) (*session.Environment, error) {
			return session.LoadWithOptions(session.LoadOptions{
				Assets:  prison.Assets,
				Version: version,
				IO:      console,
			})
		}
	}
	return &app{
		version:     version,
		console:     cfg.Console,
		loadEnv:     loadEnv,
		passphrases: newPassphraseSource(),
	}
}

func NewRootCommand(cfg Config) *cobra.Command {
	root, _ := newRootCommandWithConfig(cfg)
	return root
}

func newRootCommand() *cobra.Command {
	return NewRootCommand(Config{})
}

func newRootCommandWithConfig(
	cfg Config,
) (*cobra.Command, *passphraseSource) {
	application := newApp(cfg)
	var boxArgument string
	root := &cobra.Command{
		Use:           "prison",
		Short:         "run tools in a per-project isolated box",
		Version:       application.version,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.ArbitraryArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return application.runRootFallback(command, arguments, boxArgument)
		},
		// Prison documents only its own commands, so it has no completion
		// command.
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
	}
	baseConsole := cfg.Console
	if baseConsole == nil {
		baseConsole = ui.Default()
	}
	root.SetIn(baseConsole.InReader())
	root.SetOut(baseConsole.OutWriter())
	root.SetErr(baseConsole.ErrWriter())
	root.Flags().SetInterspersed(false)
	root.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")

	application.addUpCommand(root)
	application.addSetupCommand(root)
	application.addBuildCommand(root)
	application.addSessionCommands(root)
	application.addLifecycleCommands(root)
	application.addPruneCommand(root)
	application.addTrustCommand(root)
	application.addConfigCommands(root)
	application.addEcosystemCommands(root)
	application.addEgressCommands(root)
	application.addCheckpointCommands(root)
	application.addInmateCommands(root)
	application.addSecretCommands(root)
	application.addBrokerCommands(root)
	application.addDoctorCommand(root)
	application.addHostCommands(root)
	application.addVerifyCommand(root)
	return root, application.passphrases
}

func Execute(arguments []string) int {
	return ExecuteWithConfig(arguments, Config{})
}

func ExecuteWithConfig(arguments []string, cfg Config) int {
	errConsole := cfg.Console
	if errConsole == nil {
		errConsole = ui.Default()
	}
	root := NewRootCommand(cfg)
	root.SetArgs(arguments)
	err := root.Execute()
	if err == nil {
		return 0
	}
	var exit *ui.ExitError
	if errors.As(err, &exit) {
		if exit.Message != "" {
			fmt.Fprintln(errConsole.ErrWriter(), "error:", exit.Message)
		}
		return exit.Status
	}
	fmt.Fprintln(errConsole.ErrWriter(), "error:", err)
	return 1
}
