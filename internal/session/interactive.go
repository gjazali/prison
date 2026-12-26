package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"prison/internal/broker/control"
	"prison/internal/console"
	"prison/internal/plugin"
	"prison/internal/ui"
)

const InmateExitNotice = "outside of Prison now; run any command in the " +
	"Prison box directly with `prison run <command>`"

func InmateSessionRan(err error) bool {
	var exit *ui.ExitError
	return err == nil || errors.As(err, &exit)
}

func ReportInmateSessionExit(ioConsole *ui.Console, err error) {
	if InmateSessionRan(err) {
		ioConsole.Progress("%s", InmateExitNotice)
	}
}

func SessionCommandLine(inmate *plugin.Inmate, yolo bool) (string, error) {
	if !yolo {
		return inmate.Command.Run, nil
	}
	if strings.TrimSpace(inmate.Command.Unsafe) == "" {
		return "", fmt.Errorf("the %s inmate has no unsafe mode", inmate.Name)
	}
	return inmate.Command.Unsafe, nil
}

func (s *Session) HasInteractiveTerminal() bool {
	ioConsole := s.Console()
	return ioConsole.StdinIsTerminal() && ioConsole.StdoutIsTerminal()
}

func (s *Session) RequireInteractiveTerminal(what string) error {
	if s.HasInteractiveTerminal() {
		return nil
	}
	return fmt.Errorf(
		"%s needs an interactive terminal. Use `prison run <command...>`",
		what)
}

func (s *Session) RunShell(ctx context.Context) error {
	if err := s.RequireRunning(ctx); err != nil {
		return err
	}
	if err := s.RequireInteractiveTerminal("shell"); err != nil {
		return err
	}
	client, err := s.EnsureBrokerReady(ctx)
	if err != nil {
		return err
	}
	return s.ExecInteractive(ctx, client, "exec bash -l", true)
}

func (s *Session) RunCommand(ctx context.Context, arguments []string) error {
	if err := s.RequireRunning(ctx); err != nil {
		return err
	}
	client, err := s.EnsureBrokerReady(ctx)
	if err != nil {
		return err
	}
	return s.ExecInteractive(ctx, client, strings.Join(arguments, " "),
		s.HasInteractiveTerminal())
}

func (s *Session) RunInmate(
	ctx context.Context, name string, yolo bool,
) error {
	inmate, enabled := s.InmateByName(name)
	if !enabled {
		return s.unknownSessionError(name)
	}
	if err := s.RequireRunning(ctx); err != nil {
		return err
	}
	if err := s.RequireInteractiveTerminal(name); err != nil {
		return err
	}
	line, err := SessionCommandLine(inmate, yolo)
	if err != nil {
		return err
	}
	if yolo {
		s.Console().Warn(
			"the %s inmate will not ask before unsafe actions", inmate.Name)
	}
	if err := s.requireCommandInBox(ctx, inmate, line); err != nil {
		return err
	}
	client, err := s.EnsureBrokerReady(ctx)
	if err != nil {
		return err
	}
	if inmate.Auth != nil {
		if err := s.EnsureInmateAuthReady(ctx, client, inmate); err != nil {
			return err
		}
		s.SyncInmateAuth(ctx, client, inmate)
	}
	s.TakeAutoCheckpoint(AutoCheckpointLabel("before", inmate.Name, yolo))
	err = s.ExecInteractive(ctx, client, "exec "+line, true)
	if InmateSessionRan(err) {
		s.TakeAutoCheckpoint(AutoCheckpointLabel("after", inmate.Name, yolo))
	}
	ReportInmateSessionExit(s.Console(), err)
	return err
}

func (s *Session) ExecInteractive(
	ctx context.Context, client control.BrokerControl, line string, tty bool,
) error {
	term := s.ResolveTerm(ctx)
	environment, err := s.ExecEnvironment(ctx, client, term)
	if err != nil {
		return err
	}
	ioConsole := s.Console()
	stdin := ioConsole.InReader()
	var resizes <-chan struct{}
	if tty && ioConsole.StdinIsTerminal() {
		if file, ok := stdin.(*os.File); ok && file == os.Stdin {
			if held, err := console.Open(); err != nil {
				ioConsole.Warn("cannot set up the terminal: %v", err)
			} else {
				defer held.Close()
				stdin = held.Stdin()
				resizes = held.Resizes()
			}
		}
	}
	rows, columns := ioConsole.TerminalSize()
	status, err := s.Exec(ctx, ExecRequest{
		Command: []string{"bash", "-lc", fmt.Sprintf(
			"stty rows %d cols %d 2>/dev/null; %s", rows, columns, line)},
		TTY:         tty,
		Interactive: true,
		WorkDir:     WorkspaceDir,
		Environment: environment,
		Stdin:       stdin,
		Stdout:      ioConsole.OutWriter(),
		Stderr:      ioConsole.ErrWriter(),
		Resizes:     resizes,
	})
	if tty && ctx.Err() != nil {
		_, _ = fmt.Fprint(ioConsole.OutWriter(), "\x1b[?25h")
	}
	if err != nil {
		return err
	}
	if status != 0 {
		return &ui.ExitError{Status: status}
	}
	return nil
}

func (s *Session) unknownSessionError(name string) error {
	if known, err := s.Registry.Get(name); err == nil {
		return fmt.Errorf("%s is not enabled in this box. Add it to "+
			"`inmates` under [prison] in %s and run `prison trust`, or add "+
			"it to %s",
			known.Name, ProjectConfigFileName, s.Root.ConfigFile())
	}
	return fmt.Errorf("unknown command %q. Run `prison help`", name)
}

func (s *Session) requireCommandInBox(
	ctx context.Context, inmate *plugin.Inmate, line string,
) error {
	program := strings.Fields(line)
	if len(program) == 0 {
		return fmt.Errorf("the %s inmate has no command", inmate.Name)
	}
	result, err := s.Probe(ctx, program[:1], "")
	if err != nil {
		return err
	}
	if result.Has(program[0]) {
		return nil
	}
	wanted, err := s.resolveBoxImageTag()
	if err != nil {
		return err
	}
	if s.imageOverride() != "" {
		return fmt.Errorf("PRISON_IMAGE image %s has no %s for the %s "+
			"inmate. Unset PRISON_IMAGE",
			wanted, program[0], inmate.Name)
	}
	if created := s.recordedBoxImage(); created != "" && created != wanted {
		return fmt.Errorf("this box uses image %s, which has no %s. The %s "+
			"inmate needs %s. Run `prison up --recreate`",
			created, program[0], inmate.Name, wanted)
	}
	return fmt.Errorf("image %s has no %s. Make sure that the Dockerfile "+
		"of the %s inmate installs it. Run `prison inmate show %s`",
		wanted, program[0], inmate.Name, inmate.Name)
}

func (s *Session) recordedBoxImage() string {
	if s.Record == nil || s.Record.Box == nil {
		return ""
	}
	return s.Record.Box.Image
}

func (s *Session) resolveBoxImageTag() (string, error) {
	if image := s.imageOverride(); image != "" {
		return image, nil
	}
	revisions, err := s.Root.InmateRevisions()
	if err != nil {
		return "", err
	}
	plan, err := s.ImagePlan(revisions)
	if err != nil {
		return "", err
	}
	return plan.Final, nil
}
