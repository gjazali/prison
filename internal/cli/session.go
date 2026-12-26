package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"prison/internal/broker/control"
	"prison/internal/checkpoint"
	"prison/internal/config"
	"prison/internal/console"
	"prison/internal/plugin"
	"prison/internal/session"
	"prison/internal/ui"
)

func init() {
	registerGroup(addSessionCommands)
}

func addSessionCommands(root *cobra.Command) {
	root.AddCommand(newShellCommand(), newRunCommand())
}

func newShellCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "shell",
		Short: "open a login shell in this project's box",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runShell(boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

func newRunCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "run <command...>",
		Short: "run a command in this project's box",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runRun(boxArgument, arguments)
		},
	}
	command.Flags().SetInterspersed(false)
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name, slug, or project id")
	return command
}

// runRootFallback treats an unknown first argument as an inmate name.
func runRootFallback(command *cobra.Command, arguments []string,
	rootBox string) error {
	if len(arguments) == 0 {
		return command.Help()
	}
	name, boxArgument, yolo, err := parseInmateSessionArgs(arguments, rootBox)
	if err != nil {
		return err
	}
	return runInmateSession(name, boxArgument, yolo)
}

func parseInmateSessionArgs(arguments []string,
	defaultBox string) (name, boxArgument string, yolo bool, err error) {
	name = arguments[0]
	boxArgument = defaultBox
	for index := 1; index < len(arguments); index++ {
		argument := arguments[index]
		switch {
		case argument == "--yolo":
			yolo = true
		case argument == "--box":
			if index+1 >= len(arguments) {
				return "", "", false, fmt.Errorf(
					"flag --box needs a box name, slug, or project id")
			}
			index++
			boxArgument = arguments[index]
		case strings.HasPrefix(argument, "--box="):
			boxArgument = strings.TrimPrefix(argument, "--box=")
		default:
			return "", "", false, fmt.Errorf(
				"unexpected argument %q. A session takes only `--box` and `--yolo`",
				argument)
		}
	}
	return name, boxArgument, yolo, nil
}

func runShell(boxArgument string) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := openSessionForBox(boxArgument)
	if err != nil {
		return err
	}
	if err := current.RequireRunning(ctx); err != nil {
		return err
	}
	if err := requireInteractiveTerminal("shell"); err != nil {
		return err
	}
	client, err := current.EnsureBrokerReady(ctx)
	if err != nil {
		return err
	}
	return execInBox(ctx, current, client, "exec bash -l", true)
}

func runRun(boxArgument string, arguments []string) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := openSessionForBox(boxArgument)
	if err != nil {
		return err
	}
	if err := current.RequireRunning(ctx); err != nil {
		return err
	}
	client, err := current.EnsureBrokerReady(ctx)
	if err != nil {
		return err
	}
	return execInBox(ctx, current, client, strings.Join(arguments, " "),
		hasInteractiveTerminal())
}

func runInmateSession(name, boxArgument string, yolo bool) error {
	ctx, cancel := commandContext()
	defer cancel()
	current, err := openSessionForBox(boxArgument)
	if err != nil {
		return err
	}
	inmate, enabled := current.InmateByName(name)
	if !enabled {
		return unknownSessionError(current, name)
	}
	if err := current.RequireRunning(ctx); err != nil {
		return err
	}
	if err := requireInteractiveTerminal(name); err != nil {
		return err
	}
	line, err := sessionCommandLine(inmate, yolo)
	if err != nil {
		return err
	}
	if yolo {
		ui.Warn("the %s inmate will not ask before unsafe actions", inmate.Name)
	}
	if err := requireCommandInBox(ctx, current, inmate, line); err != nil {
		return err
	}
	client, err := current.EnsureBrokerReady(ctx)
	if err != nil {
		return err
	}
	if inmate.Auth != nil {
		if err := current.EnsureInmateAuthReady(ctx, client, inmate); err != nil {
			return err
		}
		current.SyncInmateAuth(ctx, client, inmate)
	}
	takeAutoSessionCheckpoint(current, inmateSessionCheckpointLabel("before", inmate.Name, yolo))
	err = execInBox(ctx, current, client, "exec "+line, true)
	if inmateSessionRan(err) {
		takeAutoSessionCheckpoint(current, inmateSessionCheckpointLabel("after", inmate.Name, yolo))
	}
	reportInmateSessionExit(err)
	return err
}

const inmateExitNotice = "outside of Prison now; run any command in the Prison box directly with `prison run <command>`"

func inmateSessionRan(err error) bool {
	var exit *ui.ExitError
	return err == nil || errors.As(err, &exit)
}

func inmateSessionCheckpointLabel(stage, inmateName string, yolo bool) string {
	if yolo {
		return fmt.Sprintf("auto: %s %s (--yolo)", stage, inmateName)
	}
	return fmt.Sprintf("auto: %s %s", stage, inmateName)
}

func takeAutoSessionCheckpoint(current *session.Session, label string) {
	if current == nil || current.IsHostlessMode() || current.Directory == "" ||
		!config.ResolveCheckpointAuto(current.Config, current.Global) {
		return
	}
	store, err := openCheckpointStore(current)
	if err != nil {
		ui.Warn("skipping automatic checkpoint: %v", err)
		return
	}
	unlock, err := store.Lock()
	if err != nil {
		ui.Warn("skipping automatic checkpoint: %v", err)
		return
	}
	defer unlock()

	recorded, created, err := store.TakeWithOptions(label, checkpoint.TakeOptions{
		IfChanged:    true,
		Automatic:    true,
		MaxAutomatic: resolveMaxAutoCheckpoints(current),
	})
	if err != nil {
		ui.Warn("skipping automatic checkpoint: %v", err)
		return
	}
	reportCheckpointWarnings(recorded.Warnings)
	if created {
		reportCheckpointSkips(recorded.Skipped)
		ui.Progress("checkpoint %s recorded (%s)", recorded.ID, recorded.Label)
	}
}

func reportInmateSessionExit(err error) {
	if inmateSessionRan(err) {
		ui.Progress("%s", inmateExitNotice)
	}
}

func sessionCommandLine(inmate *plugin.Inmate, yolo bool) (string, error) {
	if !yolo {
		return inmate.Command.Run, nil
	}
	if strings.TrimSpace(inmate.Command.Unsafe) == "" {
		return "", fmt.Errorf("the %s inmate has no unsafe mode", inmate.Name)
	}
	return inmate.Command.Unsafe, nil
}

func unknownSessionError(current *session.Session, name string) error {
	if known, err := current.Registry.Get(name); err == nil {
		return fmt.Errorf("%s is not enabled in this box. Add it to "+
			"`inmates` under [prison] in %s and run `prison trust`, or add "+
			"it to %s",
			known.Name, session.ProjectConfigFileName,
			current.Root.ConfigFile())
	}
	return fmt.Errorf("unknown command %q. Run `prison help`", name)
}

func requireCommandInBox(ctx context.Context, current *session.Session,
	inmate *plugin.Inmate, line string) error {
	program := strings.Fields(line)
	if len(program) == 0 {
		return fmt.Errorf("the %s inmate has no command",
			inmate.Name)
	}
	result, err := current.Probe(ctx, program[:1], "")
	if err != nil {
		return err
	}
	if result.Has(program[0]) {
		return nil
	}
	wanted, err := resolveBoxImageTag(current)
	if err != nil {
		return err
	}
	if current.Overrides.Image != "" {
		return fmt.Errorf("PRISON_IMAGE image %s has no %s for the %s "+
			"inmate. Unset PRISON_IMAGE",
			wanted, program[0], inmate.Name)
	}
	if created := recordedBoxImage(current); created != "" && created != wanted {
		return fmt.Errorf("this box uses image %s, which has no %s. The %s "+
			"inmate needs %s. Run `prison up --recreate`",
			created, program[0], inmate.Name, wanted)
	}
	return fmt.Errorf("image %s has no %s. Make sure that the Dockerfile "+
		"of the %s inmate installs it. Run `prison inmate show %s`",
		wanted, program[0], inmate.Name, inmate.Name)
}

func recordedBoxImage(current *session.Session) string {
	if current.Record == nil || current.Record.Box == nil {
		return ""
	}
	return current.Record.Box.Image
}

func resolveBoxImageTag(current *session.Session) (string, error) {
	if current.Overrides.Image != "" {
		return current.Overrides.Image, nil
	}
	revisions, err := current.Root.InmateRevisions()
	if err != nil {
		return "", err
	}
	plan, err := current.ImagePlan(revisions)
	if err != nil {
		return "", err
	}
	return plan.Final, nil
}

func execInBox(ctx context.Context, current *session.Session,
	client control.BrokerControl, line string, tty bool) error {
	term := current.ResolveTerm(ctx)
	environment, err := current.ExecEnvironment(ctx, client, term)
	if err != nil {
		return err
	}
	stdin := io.Reader(os.Stdin)
	var resizes <-chan struct{}
	if tty {
		if held, err := console.Open(); err != nil {
			ui.Warn("cannot set up the terminal: %v", err)
		} else {
			defer held.Close()
			stdin = held.Stdin()
			resizes = held.Resizes()
		}
	}
	rows, columns := ui.TerminalSize()
	status, err := current.Exec(ctx, session.ExecRequest{
		Command: []string{"bash", "-lc", fmt.Sprintf(
			"stty rows %d cols %d 2>/dev/null; %s", rows, columns, line)},
		TTY:         tty,
		Interactive: true,
		WorkDir:     session.WorkspaceDir,
		Environment: environment,
		Stdin:       stdin,
		Stdout:      os.Stdout,
		Stderr:      os.Stderr,
		Resizes:     resizes,
	})
	if err != nil {
		return err
	}
	if status != 0 {
		return &ui.ExitError{Status: status}
	}
	return nil
}

func hasInteractiveTerminal() bool {
	return ui.StdinIsTerminal() && ui.StdoutIsTerminal()
}

func requireInteractiveTerminal(what string) error {
	if hasInteractiveTerminal() {
		return nil
	}
	return fmt.Errorf(
		"%s needs an interactive terminal. Use `prison run <command...>`",
		what)
}
