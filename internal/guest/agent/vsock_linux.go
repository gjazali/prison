//go:build linux

package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

type vsockAddr struct {
	cid  uint32
	port uint32
}

func (a vsockAddr) Network() string { return "vsock" }
func (a vsockAddr) String() string {
	return fmt.Sprintf("vsock(%d:%d)", a.cid, a.port)
}

// vsockConn wraps a non-blocking AF_VSOCK `*os.File` as a `net.Conn` without
// calling `net.FileConn` (which rejects AF_VSOCK) or `file.Fd()` (which clears
// O_NONBLOCK and breaks Go's runtime netpoller deadlines).
type vsockConn struct {
	file   *os.File
	reader *bufio.Reader
	port   int
}

func (c *vsockConn) Read(b []byte) (int, error) {
	if c.reader != nil {
		if c.reader.Buffered() > 0 {
			return c.reader.Read(b)
		}
		c.reader = nil
	}
	return c.file.Read(b)
}
func (c *vsockConn) Write(b []byte) (int, error) { return c.file.Write(b) }
func (c *vsockConn) Close() error                { return c.file.Close() }
func (c *vsockConn) LocalAddr() net.Addr         { return vsockAddr{cid: unix.VMADDR_CID_ANY} }
func (c *vsockConn) RemoteAddr() net.Addr {
	return vsockAddr{cid: unix.VMADDR_CID_HOST, port: uint32(c.port)}
}
func (c *vsockConn) SetDeadline(t time.Time) error      { return c.file.SetDeadline(t) }
func (c *vsockConn) SetReadDeadline(t time.Time) error  { return c.file.SetReadDeadline(t) }
func (c *vsockConn) SetWriteDeadline(t time.Time) error { return c.file.SetWriteDeadline(t) }

func (c *vsockConn) CloseWrite() error {
	raw, err := c.file.SyscallConn()
	if err != nil {
		return err
	}
	var shutdownErr error
	if err := raw.Control(func(fd uintptr) {
		shutdownErr = unix.Shutdown(int(fd), unix.SHUT_WR)
	}); err != nil {
		return err
	}
	return shutdownErr
}

func DialHostVsock(ctx context.Context, port int,
	timeout time.Duration) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_VSOCK,
		unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	addr := &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: uint32(port)}
	err = unix.Connect(fd, addr)
	if err != nil && !errors.Is(err, unix.EINPROGRESS) &&
		!errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
		unix.Close(fd)
		return nil, err
	}
	if err != nil {
		for {
			if ctx.Err() != nil {
				unix.Close(fd)
				return nil, ctx.Err()
			}
			remaining := time.Until(deadline)
			if remaining <= 0 {
				unix.Close(fd)
				return nil, os.ErrDeadlineExceeded
			}
			waitMS := int(min(remaining.Milliseconds(), 100))
			if waitMS < 1 {
				waitMS = 1
			}
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
			n, pollErr := unix.Poll(fds, waitMS)
			if errors.Is(pollErr, unix.EINTR) {
				continue
			}
			if pollErr != nil {
				unix.Close(fd)
				return nil, pollErr
			}
			if n == 0 {
				continue
			}
			soErr, optErr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
			if optErr != nil {
				unix.Close(fd)
				return nil, optErr
			}
			if soErr != 0 {
				unix.Close(fd)
				return nil, unix.Errno(soErr)
			}
			break
		}
	}
	return &vsockConn{file: os.NewFile(uintptr(fd), "vsock"), port: port}, nil
}
