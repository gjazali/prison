package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"prison/internal/console"
	"prison/internal/isolator"
	"prison/internal/machine"
)

const GuestBinary = machine.GuestBinary

const readinessTimeout = 60 * time.Second

const readinessInterval = time.Second

const guestOutputLimit = 1 << 20

// cappedBuffer reports a full write so that the command will not fail.
type cappedBuffer struct {
	bytes.Buffer
}

func (buffer *cappedBuffer) Write(data []byte) (int, error) {
	room := max(guestOutputLimit-buffer.Len(), 0)
	buffer.Buffer.Write(data[:min(len(data), room)])
	return len(data), nil
}

type ExecRequest struct {
	Command     []string
	TTY         bool
	Interactive bool
	WorkDir     string
	Environment []string
	Stdin       io.Reader
	Stdout      io.Writer
	Stderr      io.Writer
	Resizes     <-chan struct{}
}

func (s *Session) Exec(ctx context.Context, request ExecRequest) (int, error) {
	workDir := request.WorkDir
	if workDir == "" {
		workDir = WorkspaceDir
	}
	return s.Isolator.Exec(ctx, isolator.ExecSpec{
		Box:         s.BoxName,
		Command:     request.Command,
		TTY:         request.TTY,
		Interactive: request.Interactive,
		WorkDir:     workDir,
		UID:         s.HostUID,
		GID:         s.HostGID,
		Environment: request.Environment,
		Stdin:       request.Stdin,
		Stdout:      request.Stdout,
		Stderr:      request.Stderr,
		Resizes:     request.Resizes,
	})
}

func (s *Session) RunQuiet(ctx context.Context, command ...string) (int, string, error) {
	output := &cappedBuffer{}
	status, err := s.Exec(ctx, ExecRequest{
		Command: command,
		Stdout:  output,
		Stderr:  output,
	})
	return status, output.String(), err
}

func (s *Session) runShell(ctx context.Context, line string,
	environment []string, tty bool) (int, error) {
	ioConsole := s.Console()
	request := ExecRequest{
		Command:     []string{"bash", "-lc", line},
		Environment: environment,
		Stdout:      ioConsole.OutWriter(),
		Stderr:      ioConsole.ErrWriter(),
	}
	if tty {
		if held, err := console.OpenOutput(); err == nil {
			defer held.Close()
			rows, columns := ioConsole.TerminalSize()
			request.Command = []string{"bash", "-lc", fmt.Sprintf(
				"stty rows %d cols %d 2>/dev/null; %s", rows, columns, line)}
			request.TTY = true
			request.Stdin = held.Stdin()
			request.Resizes = held.Resizes()
		}
	}
	status, err := s.Exec(ctx, request)
	if request.TTY && ctx.Err() != nil {
		_, _ = fmt.Fprint(ioConsole.OutWriter(), "\x1b[?25h")
	}
	return status, err
}

type ProbeResult struct {
	Commands map[string]bool `json:"commands"`
	Terminfo bool            `json:"terminfo"`
}

func (p ProbeResult) Has(command string) bool {
	return p.Commands[command]
}

func (s *Session) Probe(ctx context.Context, commands []string,
	term string) (ProbeResult, error) {
	result := ProbeResult{Commands: map[string]bool{}}
	if len(commands) == 0 && term == "" {
		return result, nil
	}
	arguments := []string{GuestBinary, "probe"}
	if len(commands) > 0 {
		arguments = append(arguments, "--command", strings.Join(commands, ","))
	}
	if term != "" {
		arguments = append(arguments, "--term", term)
	}
	output := &cappedBuffer{}
	status, err := s.Exec(ctx, ExecRequest{Command: arguments, Stdout: output})
	if err != nil {
		return result, fmt.Errorf("cannot probe the box: %w", err)
	}
	if status != 0 {
		return result, fmt.Errorf(
			"the box probe failed. Run `prison rm`, then `prison up`")
	}
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		return result, fmt.Errorf("the box probe returned invalid output: %w", err)
	}
	if result.Commands == nil {
		result.Commands = map[string]bool{}
	}
	return result, nil
}

func (s *Session) probeInmateCommands(
	ctx context.Context,
) (ProbeResult, error) {
	var commands []string
	for _, inmate := range s.Inmates {
		if inmate == nil {
			continue
		}
		if name := FirstWord(inmate.Command.Run); name != "" {
			commands = append(commands, name)
		}
	}
	if len(commands) == 0 {
		return ProbeResult{Commands: map[string]bool{}}, nil
	}
	return s.Probe(ctx, commands, "")
}

func FirstWord(line string) string {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func (s *Session) WaitUntilReady(ctx context.Context) error {
	deadline := time.Now().Add(readinessTimeout)
	var lastOutput string
	for {
		status, output, err := s.RunQuiet(ctx, GuestBinary, "ready")
		if err == nil && status == 0 {
			return nil
		}
		if output != "" {
			lastOutput = strings.TrimSpace(output)
		}
		if time.Now().After(deadline) {
			message := "the box cannot reach the broker"
			if lastOutput != "" {
				message += ": " + lastOutput
			}
			return fmt.Errorf("%s. Run `prison broker status` or `prison up`", message)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(readinessInterval):
		}
	}
}

func (s *Session) RequireRunning(ctx context.Context) error {
	box, err := s.Isolator.Box(ctx, s.BoxName)
	if err != nil {
		return err
	}
	if !box.Exists {
		return fmt.Errorf("this project has no box. Run `prison up`")
	}
	if !box.Running {
		return fmt.Errorf("this project's box is stopped. Run `prison up`")
	}
	return nil
}

func (s *Session) ResolveTerm(ctx context.Context) string {
	term := os.Getenv("TERM")
	if term == "" || term == "dumb" {
		return "xterm-256color"
	}
	result, err := s.Probe(ctx, nil, term)
	if err != nil || result.Terminfo {
		return term
	}
	return "xterm-256color"
}
