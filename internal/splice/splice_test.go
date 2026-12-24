package splice

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"prison/internal/broker/protocol"
)

func TestNewBufferedConnDrainsBufferedBytes(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	go func() {
		_, _ = io.WriteString(client, "hello world")
		client.Close()
	}()

	reader := bufio.NewReader(server)
	if _, err := reader.Peek(5); err != nil {
		t.Fatal(err)
	}
	wrapped := NewBufferedConn(server, reader)
	got, err := io.ReadAll(wrapped)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello world" {
		t.Fatalf("ReadAll = %q, want hello world", got)
	}
}

func TestNewBufferedConnUnbufferedReturnsOriginal(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	reader := bufio.NewReader(strings.NewReader(""))
	if got := NewBufferedConn(server, reader); got != server {
		t.Fatal("NewBufferedConn returned a wrapper for an empty reader")
	}
	if got := NewBufferedConn(server, nil); got != server {
		t.Fatal("NewBufferedConn returned a wrapper for a nil reader")
	}
}

func TestStreamsMovesBothWays(t *testing.T) {
	clientSide, clientPeer := tcpPair(t)
	upstreamSide, upstreamPeer := tcpPair(t)
	done := make(chan int64, 1)
	go func() { done <- Streams(clientSide, upstreamSide, time.Second) }()

	_, _ = io.WriteString(clientPeer, "ping")
	buffer := make([]byte, 4)
	if _, err := io.ReadFull(upstreamPeer, buffer); err != nil || string(buffer) != "ping" {
		t.Fatalf("upstream read %q, %v", buffer, err)
	}
	_, _ = io.WriteString(upstreamPeer, "pong!")
	buffer = make([]byte, 5)
	if _, err := io.ReadFull(clientPeer, buffer); err != nil || string(buffer) != "pong!" {
		t.Fatalf("client read %q, %v", buffer, err)
	}
	_ = clientPeer.(*net.TCPConn).CloseWrite()
	rest := make([]byte, 1)
	if _, err := upstreamPeer.Read(rest); err != io.EOF {
		t.Fatalf("upstream did not see the half-close: %v", err)
	}
	upstreamPeer.Close()
	select {
	case moved := <-done:
		if moved != 9 {
			t.Fatalf("moved = %d, want 9", moved)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Streams did not return")
	}
}

func TestStreamsIdleTimeout(t *testing.T) {
	clientSide, tunnelClient := net.Pipe()
	tunnelUpstream, upstreamSide := net.Pipe()
	defer clientSide.Close()
	defer upstreamSide.Close()
	done := make(chan int64, 1)
	go func() {
		done <- Streams(tunnelClient, tunnelUpstream, 300*time.Millisecond)
	}()
	for round := range 3 {
		time.Sleep(150 * time.Millisecond)
		go func() { _, _ = clientSide.Write([]byte("x")) }()
		buffer := make([]byte, 1)
		if _, err := upstreamSide.Read(buffer); err != nil {
			t.Fatalf("Read() in round %d = %v, want nil", round, err)
		}
	}
	select {
	case <-done:
		t.Fatal("Streams ended while traffic was active")
	default:
	}
	select {
	case moved := <-done:
		if moved != 3 {
			t.Fatalf("moved = %d, want 3", moved)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Streams did not stop after idle timeout")
	}
}

func TestDatagramsBidirectionalAndIdleExpiry(t *testing.T) {
	clientStream, brokerStream := net.Pipe()
	brokerUpstream, remoteUpstream := net.Pipe()
	defer clientStream.Close()
	defer remoteUpstream.Close()

	movedCh := make(chan int64, 1)
	go func() {
		movedCh <- Datagrams(brokerStream, brokerUpstream, 180*time.Millisecond)
	}()

	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := remoteUpstream.Read(buf)
			if err != nil {
				return
			}
			if _, err := remoteUpstream.Write(append([]byte("ok:"), buf[:n]...)); err != nil {
				return
			}
		}
	}()

	scratch := make([]byte, 1024)
	for round := range 3 {
		time.Sleep(100 * time.Millisecond)
		if err := protocol.WriteDatagram(clientStream, []byte("ping")); err != nil {
			t.Fatalf("round %d WriteDatagram: %v", round, err)
		}
		reply, err := protocol.ReadDatagram(clientStream, scratch)
		if err != nil {
			t.Fatalf("round %d ReadDatagram: %v", round, err)
		}
		if !bytes.Equal(reply, []byte("ok:ping")) {
			t.Fatalf("round %d reply = %q, want ok:ping", round, reply)
		}
	}

	select {
	case moved := <-movedCh:
		want := int64(3 * (len("ping") + len("ok:ping")))
		if moved != want {
			t.Fatalf("moved = %d, want %d", moved, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Datagrams did not stop after idle timeout")
	}
}

func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	dialed, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server := <-accepted
	t.Cleanup(func() { dialed.Close(); server.Close() })
	return server, dialed
}
