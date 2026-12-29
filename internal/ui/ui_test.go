package ui

import (
	"bytes"
	"errors"
	"io"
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
	Default().Warn("hello")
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
	rows, cols = console.ErrTerminalSize()
	if rows != 24 || cols != 80 {
		t.Fatalf("ErrTerminalSize on buffer = %dx%d, want 24x80", rows, cols)
	}

	console.WindowSize = func() (int, int) { return 40, 120 }
	rows, cols = console.TerminalSize()
	if rows != 40 || cols != 120 {
		t.Fatalf("TerminalSize with hook = %dx%d, want 40x120", rows, cols)
	}
	rows, cols = console.ErrTerminalSize()
	if rows != 40 || cols != 120 {
		t.Fatalf("ErrTerminalSize with hook = %dx%d, want 40x120", rows, cols)
	}

	console.WindowSize = func() (int, int) { return 0, -1 }
	rows, cols = console.TerminalSize()
	if rows != 24 || cols != 80 {
		t.Fatalf("TerminalSize with invalid hook = %dx%d, want 24x80", rows, cols)
	}
	rows, cols = console.ErrTerminalSize()
	if rows != 24 || cols != 80 {
		t.Fatalf("ErrTerminalSize with invalid hook = %dx%d, want 24x80",
			rows, cols)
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
	if rows, cols := nilConsole.ErrTerminalSize(); rows <= 0 || cols <= 0 {
		t.Fatalf("nil Console ErrTerminalSize = %dx%d, want positive dimensions",
			rows, cols)
	}

	var nilFile *os.File
	typedNilConsole := &Console{In: nilFile, Out: nilFile, Err: nilFile}
	if typedNilConsole.StdinIsTerminal() ||
		typedNilConsole.StdoutIsTerminal() ||
		typedNilConsole.StderrIsTerminal() {
		t.Fatal("typed-nil *os.File reported terminal = true")
	}
	errTermConsole := &Console{
		Err:           &errBuf,
		ErrIsTerminal: func() bool { return true },
	}
	if !errTermConsole.StderrIsTerminal() {
		t.Fatal("StderrIsTerminal with hook = false, want true")
	}
	if console.StderrIsTerminal() {
		t.Fatal("StderrIsTerminal on buffer = true, want false")
	}
	if rows, cols := typedNilConsole.TerminalSize(); rows != 24 || cols != 80 {
		t.Fatalf("typed-nil *os.File TerminalSize = %dx%d, want 24x80", rows, cols)
	}
	if _, err := typedNilConsole.ReadSecret("passphrase: "); err == nil {
		t.Fatal("typed-nil *os.File ReadSecret = nil, want error")
	}
}

func TestConsoleReadLine(t *testing.T) {
	t.Parallel()
	var errBuf bytes.Buffer
	console := NewConsole(
		strings.NewReader("  first  \nsecond"), io.Discard, &errBuf)
	first, err := console.ReadLine("one: ")
	if err != nil || first != "first" {
		t.Fatalf("first ReadLine = %q, %v; want first, nil", first, err)
	}
	second, err := console.ReadLine("two: ")
	if err != nil || second != "second" {
		t.Fatalf("second ReadLine = %q, %v; want second, nil", second, err)
	}
	if _, err := console.ReadLine("three: "); !errors.Is(err, io.EOF) {
		t.Fatalf("third ReadLine err = %v, want io.EOF", err)
	}
	if got := errBuf.String(); got != "one: two: three: " {
		t.Fatalf("prompts = %q, want %q", got, "one: two: three: ")
	}
}

type partialErrorReader struct {
	data string
	err  error
	read bool
}

func (r *partialErrorReader) Read(p []byte) (int, error) {
	if r.read {
		return 0, r.err
	}
	r.read = true
	n := copy(p, r.data)
	return n, r.err
}

func TestConsoleReadLineAndConfirmFailOnReadError(t *testing.T) {
	t.Parallel()
	boom := errors.New("read failed")
	var errBuf bytes.Buffer
	console := &Console{
		In:           &partialErrorReader{data: "partial", err: boom},
		Out:          io.Discard,
		Err:          &errBuf,
		InIsTerminal: func() bool { return true },
	}
	if _, err := console.ReadLine("prompt: "); !errors.Is(err, boom) {
		t.Fatalf("ReadLine err = %v, want %v", err, boom)
	}

	confirmConsole := &Console{
		In:           &partialErrorReader{data: "y", err: boom},
		Out:          io.Discard,
		Err:          &errBuf,
		InIsTerminal: func() bool { return true },
	}
	if confirmConsole.Confirm("continue?") {
		t.Fatal("Confirm = true on non-EOF read error, want false")
	}
}
