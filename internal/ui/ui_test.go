package ui

import (
	"bytes"
	"strings"
	"testing"
)

func TestConsoleStreamsAndConsecutiveConfirms(t *testing.T) {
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
