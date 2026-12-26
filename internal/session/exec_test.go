package session

import (
	"bytes"
	"context"
	"io"
	"runtime"
	"strings"
	"testing"

	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/isolator/isolatortest"
	"prison/internal/ui"
)

func TestCappedBufferDropsExtraOutput(t *testing.T) {
	buffer := &cappedBuffer{}
	chunk := bytes.Repeat([]byte("x"), guestOutputLimit-1)
	for range 2 {
		count, err := buffer.Write(chunk)
		if count != len(chunk) || err != nil {
			t.Fatalf("Write = %d, %v, want %d, nil", count, err, len(chunk))
		}
	}
	if buffer.Len() != guestOutputLimit {
		t.Errorf("Len = %d, want %d", buffer.Len(), guestOutputLimit)
	}
}

func newProbeFake() *isolatortest.Fake {
	fake := isolatortest.New()
	fake.OnExec = func(_ context.Context, spec isolator.ExecSpec) (int, error) {
		if len(spec.Command) >= 2 && spec.Command[0] == GuestBinary && spec.Command[1] == "probe" {
			if spec.Stdout != nil {
				_, _ = spec.Stdout.Write([]byte(`{"commands":{},"terminfo":true}`))
			}
		}
		return 0, nil
	}
	return fake
}

func TestRunShellWithoutTTY(t *testing.T) {
	fake := newProbeFake()
	s := &Session{
		Environment: &Environment{Isolator: fake},
		BoxName:     "proj.prison",
	}
	status, err := s.runShell(context.Background(), "mise use -g node@lts", []string{"A=1"}, false)
	if err != nil || status != 0 {
		t.Fatalf("runShell = %d, %v, want 0, nil", status, err)
	}
	if len(fake.ExecSpecs) != 1 {
		t.Fatalf("Exec calls = %d, want 1", len(fake.ExecSpecs))
	}
	spec := fake.ExecSpecs[0]
	if spec.TTY || spec.Interactive {
		t.Errorf("TTY=%v Interactive=%v, want false, false", spec.TTY, spec.Interactive)
	}
	if spec.Stdin != nil {
		t.Errorf("Stdin = %v, want nil", spec.Stdin)
	}
	if spec.Resizes != nil {
		t.Errorf("Resizes = %v, want nil", spec.Resizes)
	}
	if len(spec.Command) != 3 || spec.Command[2] != "mise use -g node@lts" {
		t.Errorf("Command = %q, want bash -lc mise use -g node@lts", spec.Command)
	}
}

func TestRunShellWithTTY(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("this host has no pty support")
	}
	fake := newProbeFake()
	s := &Session{
		Environment: &Environment{Isolator: fake},
		BoxName:     "proj.prison",
	}
	status, err := s.runShell(context.Background(), "mise use -g node@lts", []string{"TERM=xterm-256color"}, true)
	if err != nil || status != 0 {
		t.Fatalf("runShell = %d, %v, want 0, nil", status, err)
	}
	if len(fake.ExecSpecs) != 1 {
		t.Fatalf("Exec calls = %d, want 1", len(fake.ExecSpecs))
	}
	spec := fake.ExecSpecs[0]
	if !spec.TTY || spec.Interactive {
		t.Errorf("TTY=%v Interactive=%v, want true, false", spec.TTY, spec.Interactive)
	}
	if spec.Stdin == nil {
		t.Fatal("Stdin = nil, want lent pty")
	}
	if spec.Resizes == nil {
		t.Fatal("Resizes = nil, want resize channel")
	}
	if len(spec.Command) != 3 ||
		!strings.HasPrefix(spec.Command[2], "stty rows ") ||
		!strings.HasSuffix(spec.Command[2], "; mise use -g node@lts") {
		t.Errorf("Command = %q, want stty prefix + setup line", spec.Command)
	}
}

func TestRunSetupSetsTermWhenStdoutIsTerminal(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("this host has no pty support")
	}
	t.Setenv("TERM", "xterm-256color")

	fake := newProbeFake()
	s := &Session{
		Environment: &Environment{
			Isolator: fake,
			IO: &ui.Console{
				Out:           io.Discard,
				Err:           io.Discard,
				OutIsTerminal: func() bool { return true },
			},
		},
		BoxName: "proj.prison",
		Config: &config.Project{
			Setup: config.ProjectSetup{Commands: []string{"echo hi"}},
		},
	}
	if err := s.runSetup(context.Background(), true); err != nil {
		t.Fatalf("runSetup: %v", err)
	}
	if len(fake.ExecSpecs) != 2 {
		t.Fatalf("Exec calls = %d, want 2 (probe + setup)", len(fake.ExecSpecs))
	}
	setupSpec := fake.ExecSpecs[1]
	if !setupSpec.TTY {
		t.Errorf("setup TTY = false, want true")
	}
	foundTerm := false
	for _, entry := range setupSpec.Environment {
		if entry == "TERM=xterm-256color" {
			foundTerm = true
		}
	}
	if !foundTerm {
		t.Errorf("setup Environment = %v, want TERM=xterm-256color", setupSpec.Environment)
	}
}

func TestRunShellUsesConsoleStreamsAndTerminalSize(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("this host has no pty support")
	}
	var outBuf, errBuf bytes.Buffer
	fake := isolatortest.New()
	ctx, cancel := context.WithCancel(context.Background())
	fake.OnExec = func(_ context.Context, spec isolator.ExecSpec) (int, error) {
		if spec.Stdout != &outBuf || spec.Stderr != &errBuf {
			t.Errorf("exec streams did not match Console writers")
		}
		cancel()
		return 0, nil
	}
	s := &Session{
		Environment: &Environment{
			Isolator: fake,
			IO: &ui.Console{
				Out:        &outBuf,
				Err:        &errBuf,
				WindowSize: func() (int, int) { return 42, 132 },
			},
		},
		BoxName: "proj.prison",
	}
	status, err := s.runShell(ctx, "echo hi", nil, true)
	if err != nil || status != 0 {
		t.Fatalf("runShell = %d, %v, want 0, nil", status, err)
	}
	if len(fake.ExecSpecs) != 1 {
		t.Fatalf("Exec calls = %d, want 1", len(fake.ExecSpecs))
	}
	wantCmd := "stty rows 42 cols 132 2>/dev/null; echo hi"
	if got := fake.ExecSpecs[0].Command[2]; got != wantCmd {
		t.Errorf("Command[2] = %q, want %q", got, wantCmd)
	}
	if outBuf.String() != "\x1b[?25h" {
		t.Errorf("outBuf = %q, want cursor restore sequence", outBuf.String())
	}
}
