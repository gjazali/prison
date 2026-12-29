package cli

import (
	"context"
	"os"
	"os/signal"
	"reflect"
	"syscall"

	"github.com/spf13/cobra"

	"prison/internal/session"
	"prison/internal/ui"
)

func (a *app) consoleFor(command *cobra.Command) *ui.Console {
	var base *ui.Console
	if a != nil {
		base = a.console
	}
	if base == nil {
		base = ui.Default()
	}
	if command == nil {
		return base
	}
	in := command.InOrStdin()
	out := command.OutOrStdout()
	errOut := command.ErrOrStderr()
	if sameStream(in, base.InReader()) &&
		sameStream(out, base.OutWriter()) &&
		sameStream(errOut, base.ErrWriter()) {
		return base
	}
	return &ui.Console{
		In:            in,
		Out:           out,
		Err:           errOut,
		InIsTerminal:  base.InIsTerminal,
		OutIsTerminal: base.OutIsTerminal,
		ErrIsTerminal: base.ErrIsTerminal,
		WindowSize:    base.WindowSize,
		ConfirmPrompt: base.ConfirmPrompt,
		ReadPassword:  base.ReadPassword,
	}
}

func sameStream(left, right any) bool {
	if left == nil || right == nil {
		return left == right
	}
	leftType := reflect.TypeOf(left)
	if leftType != reflect.TypeOf(right) || !leftType.Comparable() {
		return false
	}
	return left == right
}

func (a *app) loadEnvironment(
	command *cobra.Command,
) (*session.Environment, error) {
	console := a.consoleFor(command)
	environment, err := a.loadEnv(console)
	if err != nil {
		return nil, err
	}
	if environment.IO == nil {
		environment.IO = console
	}
	return environment, nil
}

func (a *app) openSession(
	command *cobra.Command, boxArgument string,
) (*session.Session, error) {
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return nil, err
	}
	return environment.OpenTarget(boxArgument)
}

func commandContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(
		context.Background(), os.Interrupt, syscall.SIGTERM)
}
