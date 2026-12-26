package cli

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"syscall"

	"prison/internal/ui"
)

func pipeThroughConsole(
	console *ui.Console, commandLine string, input io.Reader,
) error {
	return pipeThroughWriters(
		console.OutWriter(), console.ErrWriter(), commandLine, input)
}

func pipeThroughWriters(
	out, errOut io.Writer, commandLine string, input io.Reader,
) error {
	command := exec.Command("sh", "-c", commandLine)
	command.Stdin = input
	command.Stdout = out
	command.Stderr = errOut
	if err := command.Start(); err != nil {
		return fmt.Errorf("cannot run `%s`: %w", commandLine, err)
	}
	if err := command.Wait(); err != nil && !isBrokenPipeExit(err) {
		return fmt.Errorf("`%s` failed: %w", commandLine, err)
	}
	return nil
}

// isBrokenPipeExit reports when a command exits because its consumer closes
// the pipe early (for example, quitting a pager).
func isBrokenPipeExit(err error) bool {
	if errors.Is(err, syscall.EPIPE) {
		return true
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok {
		return false
	}
	if status.Signaled() && status.Signal() == syscall.SIGPIPE {
		return true
	}
	// Shells report a child killed by SIGPIPE as exit status 128 + SIGPIPE.
	return status.Exited() && status.ExitStatus() == 128+int(syscall.SIGPIPE)
}
