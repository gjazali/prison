//go:build linux

package console

import (
	"fmt"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// OpenTerminalPair allocates a pty and returns its multiplexer end and its
// terminal device end.
func OpenTerminalPair() (*os.File, *os.File, error) {
	multiplexer, err := os.OpenFile("/dev/ptmx",
		os.O_RDWR|syscall.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot allocate a pty: %w", err)
	}
	raw, err := multiplexer.SyscallConn()
	if err != nil {
		multiplexer.Close()
		return nil, nil, fmt.Errorf("cannot access the pty descriptor: %w", err)
	}
	var number int
	var ioctlErr error
	if err := raw.Control(func(fd uintptr) {
		number, ioctlErr = unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
	}); err != nil {
		multiplexer.Close()
		return nil, nil, fmt.Errorf("cannot get the pty number: %w", err)
	}
	if ioctlErr != nil {
		multiplexer.Close()
		return nil, nil, fmt.Errorf("cannot get the pty number: %w", ioctlErr)
	}
	name := "/dev/pts/" + strconv.Itoa(number)
	if err := raw.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetPointerInt(int(fd), unix.TIOCSPTLCK, 0)
	}); err != nil {
		multiplexer.Close()
		return nil, nil, fmt.Errorf("cannot unlock the pty %s: %w", name, err)
	}
	if ioctlErr != nil {
		multiplexer.Close()
		return nil, nil, fmt.Errorf("cannot unlock the pty %s: %w", name, ioctlErr)
	}
	device, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		multiplexer.Close()
		return nil, nil, fmt.Errorf("cannot open the pty %s: %w", name, err)
	}
	return multiplexer, device, nil
}
