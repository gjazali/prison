package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"prison"
	"prison/internal/session"
	"prison/internal/ui"
)

func consoleFor(command *cobra.Command) *ui.Console {
	if command == nil {
		return ui.Default()
	}
	return ui.NewConsole(command.InOrStdin(), command.OutOrStdout(), command.ErrOrStderr())
}

func loadEnvironment() (*session.Environment, error) {
	return session.Load(prison.Assets, Version)
}

func loadEnvironmentFor(command *cobra.Command) (*session.Environment, error) {
	environment, err := session.Load(prison.Assets, Version)
	if err != nil {
		return nil, err
	}
	environment.IO = consoleFor(command)
	return environment, nil
}

func openSession() (*session.Session, error) {
	environment, err := loadEnvironment()
	if err != nil {
		return nil, err
	}
	return environment.OpenCurrent()
}

func openSessionFor(command *cobra.Command) (*session.Session, error) {
	environment, err := loadEnvironmentFor(command)
	if err != nil {
		return nil, err
	}
	return environment.OpenCurrent()
}

func commandContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}
