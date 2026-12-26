package ui

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestConsoleStreamsAndConsecutiveConfirms(t *testing.T) {
	t.Parallel()
	var out, errBuf bytes.Buffer
	console := &Console{
		In:           strings.NewReader("y\nn\nyes\n"),
		Out:          &out,
		Err:          &errBuf,
		InIsTerminal: func() bool { return true },
	}
	console.Summary("status", "ready")
	console.Progress("starting")
	console.Warn("careful")

	if got := out.String(); !strings.Contains(got, "==> status") || !strings.Contains(got, "ready") {
		t.Fatalf("out = %q", got)
	}
	if got := errBuf.String(); !strings.Contains(got, "==> starting\n") || !strings.Contains(got, "warn: careful\n") {
		t.Fatalf("err = %q", got)
	}
	if !console.Confirm("first?") {
		t.Fatal("first Confirm = false, want true")
	}
	if console.Confirm("second?") {
		t.Fatal("second Confirm = true, want false")
	}
	if !console.Confirm("third?") {
		t.Fatal("third Confirm = false, want true")
	}
}

func TestSetDefaultRedirectsAndRestores(t *testing.T) {
	var errBuf bytes.Buffer
	restore := SetDefault(NewConsole(nil, nil, &errBuf))
	Warn("hello")
	restore()
	if errBuf.String() != "warn: hello\n" {
		t.Fatalf("captured = %q", errBuf.String())
	}
}

func TestConsoleTerminalSizeAndStreamAccessors(t *testing.T) {
	t.Parallel()
	var out, errBuf bytes.Buffer
	in := strings.NewReader("input")
	console := NewConsole(in, &out, &errBuf)
	if console.InReader() != in {
		t.Fatal("InReader did not return configured reader")
	}
	if console.OutWriter() != &out {
		t.Fatal("OutWriter did not return configured writer")
	}
	if console.ErrWriter() != &errBuf {
		t.Fatal("ErrWriter did not return configured error writer")
	}

	rows, cols := console.TerminalSize()
	if rows != 24 || cols != 80 {
		t.Fatalf("TerminalSize on buffer = %dx%d, want 24x80", rows, cols)
	}

	console.WindowSize = func() (int, int) { return 40, 120 }
	rows, cols = console.TerminalSize()
	if rows != 40 || cols != 120 {
		t.Fatalf("TerminalSize with hook = %dx%d, want 40x120", rows, cols)
	}

	console.WindowSize = func() (int, int) { return 0, -1 }
	rows, cols = console.TerminalSize()
	if rows != 24 || cols != 80 {
		t.Fatalf("TerminalSize with invalid hook = %dx%d, want 24x80", rows, cols)
	}

	var nilConsole *Console
	if nilConsole.InReader() == nil || nilConsole.OutWriter() == nil ||
		nilConsole.ErrWriter() == nil {
		t.Fatal("nil Console returned nil default stream")
	}
	if rows, cols := nilConsole.TerminalSize(); rows <= 0 || cols <= 0 {
		t.Fatalf("nil Console TerminalSize = %dx%d, want positive dimensions",
			rows, cols)
	}

	var nilFile *os.File
	typedNilConsole := &Console{In: nilFile, Out: nilFile, Err: &errBuf}
	if typedNilConsole.StdinIsTerminal() || typedNilConsole.StdoutIsTerminal() {
		t.Fatal("typed-nil *os.File reported terminal = true")
	}
	if rows, cols := typedNilConsole.TerminalSize(); rows != 24 || cols != 80 {
		t.Fatalf("typed-nil *os.File TerminalSize = %dx%d, want 24x80", rows, cols)
	}
	if _, err := typedNilConsole.ReadSecret("passphrase: "); err == nil {
		t.Fatal("typed-nil *os.File ReadSecret = nil, want error")
	}
}
