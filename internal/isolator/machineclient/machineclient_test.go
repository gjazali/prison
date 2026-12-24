package machineclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/isolator"
	"prison/internal/machine"
	"prison/internal/unixrpc"
)

func startFakeVsockServer(t *testing.T, handler func(conn net.Conn, req machine.Request)) string {
	t.Helper()
	// Short temp dir under os.TempDir() keeps macOS sun_path well under 104 bytes.
	shortDir, err := os.MkdirTemp("", "mc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shortDir) })
	listener, err := net.Listen("unix", filepath.Join(shortDir, "v.sock"))
	if err != nil {
		t.Fatal(err)
	}
	socketPath := listener.Addr().String()
	t.Cleanup(func() {
		listener.Close()
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := unixrpc.ReadRawLine(c, agentReplyLimit)
				if err != nil || !strings.HasPrefix(line, "CONNECT ") {
					return
				}
				_, _ = io.WriteString(c, "OK 1024\n")
				reqLine, err := unixrpc.ReadRawLine(c, agentReplyLimit)
				if err != nil {
					return
				}
				var req machine.Request
				if json.Unmarshal([]byte(reqLine), &req) != nil {
					return
				}
				handler(c, req)
			}(conn)
		}
	}()
	return socketPath
}

func TestAskAndDialForwardAndExec(t *testing.T) {
	socket := startFakeVsockServer(t, func(conn net.Conn, req machine.Request) {
		switch req.Operation {
		case machine.OperationPing:
			_, _ = io.WriteString(conn, "{}\n")
		case machine.OperationForward:
			if req.Forward == nil || req.Forward.Port != 8123 {
				_, _ = io.WriteString(conn, `{"error":"bad port"}`+"\n")
				return
			}
			_, _ = io.WriteString(conn, "{}\n")
			buf, _ := bufio.NewReader(conn).ReadString('\n')
			_, _ = io.WriteString(conn, "echo:"+buf)
		case machine.OperationExec:
			kind, data, err := machine.ReadFrame(conn)
			if err == nil && kind == machine.FrameStdin {
				_ = machine.WriteFrame(conn, machine.FrameStdout, append([]byte("got:"), data...))
			}
			_ = machine.WriteFrame(conn, machine.FrameExit, machine.ExitPayload(7))
		}
	})

	ctx := context.Background()
	if err := Ask(ctx, socket, machine.OperationPing); err != nil {
		t.Fatalf("Ask(ping): %v", err)
	}

	fwd, err := DialForward(ctx, socket, 8123)
	if err != nil {
		t.Fatalf("DialForward: %v", err)
	}
	_, _ = io.WriteString(fwd, "hello\n")
	reply, err := bufio.NewReader(fwd).ReadString('\n')
	fwd.Close()
	if err != nil || reply != "echo:hello\n" {
		t.Fatalf("forward reply = %q, %v, want echo:hello", reply, err)
	}

	var stdout bytes.Buffer
	code, err := Exec(ctx, socket, isolator.ExecSpec{
		Box:         "demo",
		Command:     []string{"cat"},
		Interactive: true,
		Stdin:       strings.NewReader("payload"),
		Stdout:      &stdout,
	})
	if err != nil || code != 7 || stdout.String() != "got:payload" {
		t.Fatalf("Exec = (%d, %v, %q), want (7, nil, got:payload)", code, err, stdout.String())
	}

	stdout.Reset()
	code, err = Exec(ctx, socket, isolator.ExecSpec{
		Box:     "demo",
		Command: []string{"cat"},
		Stdin:   strings.NewReader("stream"),
		Stdout:  &stdout,
	})
	if err != nil || code != 7 || stdout.String() != "got:stream" {
		t.Fatalf("Exec(non-interactive Stdin) = (%d, %v, %q), want (7, nil, got:stream)",
			code, err, stdout.String())
	}
}
