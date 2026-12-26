package splice

import (
	"bufio"
	"net"
)

type closeWriter interface {
	CloseWrite() error
}

type bufferedConn struct {
	net.Conn
	reader     *bufio.Reader
	pendingErr error
}

// NewBufferedConn returns a `net.Conn` that drains buffered bytes and any
// saved error from `reader` before reading from `conn`.
func NewBufferedConn(conn net.Conn, reader *bufio.Reader) net.Conn {
	if reader == nil {
		return conn
	}
	if reader.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: reader}
	}
	if _, err := reader.Read(nil); err != nil {
		return &bufferedConn{Conn: conn, pendingErr: err}
	}
	return conn
}

func (c *bufferedConn) Read(buffer []byte) (int, error) {
	if c.pendingErr != nil {
		err := c.pendingErr
		c.pendingErr = nil
		return 0, err
	}
	if c.reader != nil {
		if c.reader.Buffered() > 0 {
			return c.reader.Read(buffer)
		}
		_, err := c.reader.Read(nil)
		c.reader = nil
		if err != nil {
			return 0, err
		}
	}
	return c.Conn.Read(buffer)
}

func (c *bufferedConn) CloseWrite() error {
	return CloseWrite(c.Conn)
}

// CloseWrite closes the write half of `conn` when supported, or closes `conn`.
func CloseWrite(conn net.Conn) error {
	if half, ok := conn.(closeWriter); ok {
		return half.CloseWrite()
	}
	return conn.Close()
}
