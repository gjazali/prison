package vmdriver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
)

type Command struct {
	Name      string
	Arguments []string
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
}

// CommandRunner runs a host command and returns its exit status. It returns a
// non-nil error only when the program cannot start.
type CommandRunner func(ctx context.Context, command Command) (int, error)

func RunCommand(ctx context.Context, command Command) (int, error) {
	process := exec.CommandContext(ctx, command.Name, command.Arguments...)
	process.Stdin = command.Stdin
	process.Stdout = command.Stdout
	process.Stderr = command.Stderr
	err := process.Run()
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		return exitError.ExitCode(), nil
	}
	if err != nil {
		return 0, err
	}
	return 0, nil
}

func CaptureCommand(
	ctx context.Context, runner CommandRunner, name string, arguments ...string,
) (stdout, stderr string, status int, err error) {
	var outBuf, errBuf bytes.Buffer
	status, err = runner(ctx, Command{
		Name:      name,
		Arguments: arguments,
		Stdout:    &outBuf,
		Stderr:    &errBuf,
	})
	return outBuf.String(), errBuf.String(), status, err
}
