//go:build linux

package agent

import (
	"bufio"
	"encoding/json"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/guest/procrun"
	"prison/internal/machine"
)

func askTestAgent(t *testing.T, request string) (machine.Response, bool) {
	t.Helper()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	host := os.NewFile(uintptr(pair[0]), "host")
	guest := os.NewFile(uintptr(pair[1]), "guest")
	defer host.Close()
	stopped := false
	done := make(chan struct{})
	go func() {
		handleAgentConnection(guest, &procrun.Runner{},
			log.New(io.Discard, "", 0), func() { stopped = true })
		close(done)
	}()
	if _, err := host.WriteString(request + "\n"); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(host).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	<-done
	var response machine.Response
	if err := json.Unmarshal(line, &response); err != nil {
		t.Fatalf("response %q: %v", line, err)
	}
	return response, stopped
}

func TestAgentAnswersPing(t *testing.T) {
	response, stopped := askTestAgent(t, `{"operation":"ping"}`)
	if response.Error != "" || stopped {
		t.Errorf("ping = %+v, stopped %v, want no error", response, stopped)
	}
}

func TestAgentShutsDownAfterAnswering(t *testing.T) {
	response, stopped := askTestAgent(t, `{"operation":"shutdown"}`)
	if response.Error != "" || !stopped {
		t.Errorf("shutdown = %+v, stopped %v, want stopped", response, stopped)
	}
}

func TestAgentRefusesUnknownOperations(t *testing.T) {
	response, stopped := askTestAgent(t, `{"operation":"format"}`)
	if response.Error == "" || stopped {
		t.Errorf("format = %+v, stopped %v, want an error", response, stopped)
	}
}

func TestAgentRejectsMalformedJSONWithoutExecutingOperation(t *testing.T) {
	for _, malformed := range []string{
		`{"operation":"shutdown",`,
		`{"operation":"ping",`,
		`not-json`,
	} {
		response, stopped := askTestAgent(t, malformed)
		if response.Error != "the request is not valid JSON" || stopped {
			t.Errorf("malformed %q = %+v, stopped %v, want JSON error and not stopped",
				malformed, response, stopped)
		}
	}
}

func TestServeListenerAcceptsAndShutsDownCleanly(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "agent.sock")
	listener, err := unix.Socket(unix.AF_UNIX,
		unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Bind(listener, &unix.SockaddrUnix{Name: socketPath}); err != nil {
		_ = unix.Close(listener)
		t.Fatal(err)
	}
	if err := unix.Listen(listener, 16); err != nil {
		_ = unix.Close(listener)
		t.Fatal(err)
	}

	closeAgent, err := serveListener(listener, &procrun.Runner{},
		log.New(io.Discard, "", 0), func() {})
	if err != nil {
		_ = unix.Close(listener)
		t.Fatal(err)
	}

	conn, err := net.DialTimeout("unix", socketPath, 2*time.Second)
	if err != nil {
		closeAgent()
		t.Fatalf("DialTimeout: %v", err)
	}
	if _, err := io.WriteString(conn, `{"operation":"ping"}`+"\n"); err != nil {
		_ = conn.Close()
		closeAgent()
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	_ = conn.Close()
	if err != nil {
		closeAgent()
		t.Fatalf("ReadBytes: %v", err)
	}
	var response machine.Response
	if err := json.Unmarshal(line, &response); err != nil || response.Error != "" {
		closeAgent()
		t.Fatalf("ping response = %q, %v", line, err)
	}

	closed := make(chan struct{})
	go func() {
		closeAgent()
		closeAgent()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("closeAgent timed out")
	}

	if extra, err := net.DialTimeout("unix", socketPath, 200*time.Millisecond); err == nil {
		_ = extra.Close()
		t.Fatal("DialTimeout after closeAgent succeeded, want error")
	}
}

func TestAgentForwardsLoopbackPort(t *testing.T) {
	upstream, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	_, portText, _ := net.SplitHostPort(upstream.Addr().String())
	port, _ := strconv.Atoi(portText)

	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, _ := bufio.NewReader(conn).ReadString('\n')
		_, _ = io.WriteString(conn, "guest:"+line)
	}()

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	host := os.NewFile(uintptr(pair[0]), "host")
	guest := os.NewFile(uintptr(pair[1]), "guest")
	defer host.Close()

	go handleAgentConnection(guest, &procrun.Runner{},
		log.New(io.Discard, "", 0), func() {})

	if _, err := host.WriteString(`{"operation":"forward","forward":{"port":` +
		strconv.Itoa(port) + "}}\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(host)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var response machine.Response
	if err := json.Unmarshal(line, &response); err != nil || response.Error != "" {
		t.Fatalf("forward response = %s, %v", line, err)
	}
	if _, err := host.WriteString("ping\n"); err != nil {
		t.Fatal(err)
	}
	reply, err := reader.ReadString('\n')
	if err != nil || reply != "guest:ping\n" {
		t.Fatalf("forwarded reply = %q, %v, want guest:ping", reply, err)
	}
}

func TestAgentPipelinedForward(t *testing.T) {
	upstream, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	_, portText, _ := net.SplitHostPort(upstream.Addr().String())
	port, _ := strconv.Atoi(portText)

	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, _ := bufio.NewReader(conn).ReadString('\n')
		_, _ = io.WriteString(conn, "echo:"+line)
	}()

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	host := os.NewFile(uintptr(pair[0]), "host")
	guest := os.NewFile(uintptr(pair[1]), "guest")
	defer host.Close()

	go handleAgentConnection(guest, &procrun.Runner{},
		log.New(io.Discard, "", 0), func() {})

	pipelined := `{"operation":"forward","forward":{"port":` +
		strconv.Itoa(port) + "}}\npipelined\n"
	if _, err := host.WriteString(pipelined); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(host)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var response machine.Response
	if err := json.Unmarshal(line, &response); err != nil || response.Error != "" {
		t.Fatalf("forward response = %s, %v", line, err)
	}
	reply, err := reader.ReadString('\n')
	if err != nil || reply != "echo:pipelined\n" {
		t.Fatalf("pipelined reply = %q, %v, want echo:pipelined", reply, err)
	}
}
