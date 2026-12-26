//go:build linux

package agent

import (
	"bufio"
	"encoding/json"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"testing"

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
