// Package unixrpc sends and receives bounded JSON-line messages over Unix
// sockets and stream connections.
package unixrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

var ErrMessageTooLarge = errors.New("message exceeds maximum size")

// ReadLine reads a newline-terminated line of at most `limit` bytes.
func ReadLine(reader io.Reader, limit int64) ([]byte, error) {
	buffered := bufio.NewReader(io.LimitReader(reader, limit+1))
	line, err := buffered.ReadBytes('\n')
	if int64(len(line)) > limit {
		return nil, fmt.Errorf("%w (%d bytes)", ErrMessageTooLarge, limit)
	}
	if err != nil {
		return nil, err
	}
	return line, nil
}

// ReadRawLine reads a newline-terminated line one byte at a time so no bytes
// following the newline are consumed into a buffer.
func ReadRawLine(reader io.Reader, limit int) (string, error) {
	var line []byte
	buffer := make([]byte, 1)
	for {
		count, err := reader.Read(buffer)
		if count > 0 {
			if buffer[0] == '\n' {
				return strings.TrimRight(string(line), "\r"), nil
			}
			if len(line) >= limit {
				return "", fmt.Errorf("%w (%d bytes)", ErrMessageTooLarge, limit)
			}
			line = append(line, buffer[0])
		}
		if err != nil {
			return "", err
		}
	}
}

func WriteJSONLine(writer io.Writer, value any) error {
	line, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = writer.Write(append(line, '\n'))
	return err
}

// Exchange writes `request` as one JSON line, reads a bounded reply line, and
// decodes the reply into `response`.
func Exchange(conn net.Conn, deadline time.Time, limit int64,
	request, response any) error {
	if !deadline.IsZero() {
		_ = conn.SetDeadline(deadline)
	}
	if err := WriteJSONLine(conn, request); err != nil {
		return err
	}
	line, err := ReadLine(conn, limit)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(line, response); err != nil {
		return fmt.Errorf("reply is not valid JSON: %w", err)
	}
	return nil
}

// DialAndExchange connects to a Unix socket, exchanges one JSON-line request
// and response, and closes the connection.
func DialAndExchange(ctx context.Context, socket string, limit int64,
	request, response any) error {
	var dialer net.Dialer
	connection, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer connection.Close()
	deadline, _ := ctx.Deadline()
	return Exchange(connection, deadline, limit, request, response)
}
