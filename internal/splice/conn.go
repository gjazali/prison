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
	reader *bufio.Reader
}

// NewBufferedConn returns a `net.Conn` that drains buffered bytes from
// `reader` before reading from `conn`.
func NewBufferedConn(conn net.Conn, reader *bufio.Reader) net.Conn {
	if reader == nil || reader.Buffered() == 0 {
		return conn
	}
	return &bufferedConn{Conn: conn, reader: reader}
}

func (c *bufferedConn) Read(buffer []byte) (int, error) {
	if c.reader.Buffered() > 0 {
		return c.reader.Read(buffer)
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
