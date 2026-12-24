package unixrpc

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadLineRejectsOversizedMessages(t *testing.T) {
	line, err := ReadLine(strings.NewReader("{\"ok\":true}\n"), 64)
	if err != nil || string(line) != "{\"ok\":true}\n" {
		t.Fatalf("ReadLine(valid) = %q, %v", line, err)
	}
	for _, input := range []string{
		strings.Repeat("x", 65) + "\n",
		strings.Repeat("x", 65),
	} {
		if _, err := ReadLine(strings.NewReader(input), 64); !errors.Is(err, ErrMessageTooLarge) {
			t.Errorf("ReadLine(len=%d) = %v, want ErrMessageTooLarge",
				len(input), err)
		}
	}
}

func TestReadRawLinePreservesTrailingBytes(t *testing.T) {
	reader := strings.NewReader("OK 1024\r\nnext-frame")
	line, err := ReadRawLine(reader, 64)
	if err != nil || line != "OK 1024" {
		t.Fatalf("ReadRawLine = %q, %v, want OK 1024", line, err)
	}
	rest, err := io.ReadAll(reader)
	if err != nil || string(rest) != "next-frame" {
		t.Fatalf("trailing = %q, %v, want next-frame", rest, err)
	}
	if _, err := ReadRawLine(strings.NewReader(strings.Repeat("a", 10)+"\n"), 8); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("ReadRawLine(oversized) = %v, want ErrMessageTooLarge", err)
	}
}

type quirkyByteReader struct {
	data   []byte
	offset int
	step   int
}

func (r *quirkyByteReader) Read(p []byte) (int, error) {
	r.step++
	if r.step%2 == 1 {
		return 0, nil
	}
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	p[0] = r.data[r.offset]
	r.offset++
	if r.offset == len(r.data) {
		return 1, io.EOF
	}
	return 1, nil
}

func TestReadRawLineHandlesZeroReadAndFinalEOF(t *testing.T) {
	line, err := ReadRawLine(&quirkyByteReader{data: []byte("OK\n")}, 64)
	if err != nil || line != "OK" {
		t.Fatalf("ReadRawLine(quirky) = %q, %v, want OK, nil", line, err)
	}
}

func TestDialAndExchange(t *testing.T) {
	shortDir, err := os.MkdirTemp("", "urpc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shortDir) })
	socket := filepath.Join(shortDir, "test.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	type req struct {
		Name string `json:"name"`
	}
	type resp struct {
		Greeting string `json:"greeting"`
	}

	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		line, readErr := ReadLine(conn, 1024)
		if readErr != nil {
			return
		}
		if strings.Contains(string(line), `"prison"`) {
			_ = WriteJSONLine(conn, resp{Greeting: "hello prison"})
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var got resp
	if err := DialAndExchange(ctx, socket, 1024, req{Name: "prison"}, &got); err != nil {
		t.Fatalf("DialAndExchange = %v", err)
	}
	if got.Greeting != "hello prison" {
		t.Fatalf("Greeting = %q, want hello prison", got.Greeting)
	}
}
