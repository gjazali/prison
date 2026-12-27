//go:build linux

package console

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestOpenTerminalPairMultiplexerIsNonBlockingAndUnblocksOnClose(t *testing.T) {
	multiplexer, device, err := OpenTerminalPair()
	if err != nil {
		t.Fatalf("OpenTerminalPair: %v", err)
	}
	defer device.Close()

	raw, err := multiplexer.SyscallConn()
	if err != nil {
		multiplexer.Close()
		t.Fatalf("SyscallConn: %v", err)
	}
	var flags int
	var flagsErr error
	if err := raw.Control(func(fd uintptr) {
		flags, flagsErr = unix.FcntlInt(fd, unix.F_GETFL, 0)
	}); err != nil || flagsErr != nil {
		multiplexer.Close()
		t.Fatalf("F_GETFL: %v / %v", err, flagsErr)
	}
	if flags&unix.O_NONBLOCK == 0 {
		multiplexer.Close()
		t.Fatalf("O_NONBLOCK is not set on multiplexer")
	}

	readDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		_, readErr := multiplexer.Read(buf)
		readDone <- readErr
	}()
	time.Sleep(50 * time.Millisecond)
	_ = multiplexer.Close()

	select {
	case readErr := <-readDone:
		if readErr == nil {
			t.Fatal("Read() after Close() = nil error, want error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read() remained blocked after closing multiplexer")
	}
}
