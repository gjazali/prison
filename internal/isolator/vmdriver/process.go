package vmdriver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/isolator/machineclient"
	"prison/internal/isolator/vmstore"
	"prison/internal/machine"
)

// OpenConsoleLog opens `path` with `O_APPEND` so helper stderr and guest
// serial writes never overwrite offset zero.
func OpenConsoleLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_APPEND, 0o600)
}

// SpawnDetached starts `command` in its own session and writes its PID to
// `pidPath`. It returns an exit channel and a cleanup function that stops the
// process and removes `pidPath`.
func SpawnDetached(
	command *exec.Cmd,
	pidPath string,
	console *os.File,
	termGrace time.Duration,
) (<-chan struct{}, func(), error) {
	command.Stdout = console
	command.Stderr = console
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		return nil, nil, fmt.Errorf("cannot start %s: %w", command.Path, err)
	}
	pid := command.Process.Pid
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		return nil, nil, fmt.Errorf("cannot record the VMM process: %w", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(exited)
	}()
	terminate := func() {
		select {
		case <-exited:
		default:
			if termGrace > 0 {
				_ = command.Process.Signal(syscall.SIGTERM)
				select {
				case <-exited:
				case <-time.After(termGrace):
					_ = command.Process.Kill()
					<-exited
				}
			} else {
				_ = command.Process.Kill()
				<-exited
			}
		}
		_ = os.Remove(pidPath)
	}
	return exited, terminate, nil
}

// WaitForAgent polls the guest agent over `vsockPath` until it responds to
// `ping`, the VMM exits, `ctx` cancels, or `timeout` expires.
func WaitForAgent(
	ctx context.Context,
	label, vsockPath, logPath string,
	exited <-chan struct{},
	timeout, interval time.Duration,
) error {
	deadline := time.Now().Add(timeout)
	for {
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		err := machineclient.Ask(attempt, vsockPath, machine.OperationPing)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-exited:
			return fmt.Errorf("%s stopped during startup%s", label,
				vmstore.ReadLogTail(logPath, LogTailLines))
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not start within %s%s", label,
				timeout, vmstore.ReadLogTail(logPath, LogTailLines))
		}
		select {
		case <-exited:
			return fmt.Errorf("%s stopped during startup%s", label,
				vmstore.ReadLogTail(logPath, LogTailLines))
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func WaitForExit(
	ctx context.Context, timeout time.Duration, alive func() bool,
) bool {
	deadline := time.Now().Add(timeout)
	for alive() {
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return true
}

type StopProcessOptions struct {
	Label       string
	PID         int
	VsockPath   string
	StopTimeout time.Duration
	TermGrace   time.Duration
	Alive       func() bool
}

// StopProcess requests a graceful guest shutdown over vsock, optionally sends
// `SIGTERM`, and escalates to `SIGKILL` when the process stays alive.
func StopProcess(ctx context.Context, opts StopProcessOptions) error {
	if opts.PID <= 0 || !opts.Alive() {
		return nil
	}
	if opts.VsockPath != "" {
		request, cancel := context.WithTimeout(ctx, 5*time.Second)
		askErr := machineclient.Ask(request, opts.VsockPath, machine.OperationShutdown)
		cancel()
		if askErr == nil && WaitForExit(ctx, opts.StopTimeout, opts.Alive) {
			return nil
		}
	}
	if opts.TermGrace > 0 && opts.Alive() {
		_ = unix.Kill(opts.PID, unix.SIGTERM)
		if WaitForExit(context.WithoutCancel(ctx), opts.TermGrace, opts.Alive) {
			return nil
		}
	}
	if opts.Alive() {
		if err := unix.Kill(opts.PID, unix.SIGKILL); err != nil &&
			!errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("cannot stop %s: %w", opts.Label, err)
		}
	}
	if !WaitForExit(context.WithoutCancel(ctx), 5*time.Second, opts.Alive) {
		return fmt.Errorf("%s did not stop", opts.Label)
	}
	return nil
}
