package broker

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"prison/internal/broker/control"
)

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func TestForwardTableRelaysAndUnpublishes(t *testing.T) {
	box, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	go func() {
		for {
			connection, err := box.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(connection).ReadString('\n')
			connection.Write([]byte(strings.ToUpper(line)))
			connection.Close()
		}
	}()
	hostPort := freePort(t)
	table := &forwardTable{}
	err = table.publish("demo", control.PublishRequest{
		Address: "127.0.0.1",
		Ports: []control.PortForward{{Host: hostPort,
			Guest: box.Addr().(*net.TCPAddr).Port}},
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	address := "127.0.0.1:" + strconv.Itoa(hostPort)
	connection, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	connection.Write([]byte("hello\n"))
	answer, _ := bufio.NewReader(connection).ReadString('\n')
	connection.Close()
	if answer != "HELLO\n" {
		t.Errorf("answer = %q, want HELLO", answer)
	}
	table.unpublish("demo")
	if connection, err := net.Dial("tcp", address); err == nil {
		connection.Close()
		t.Error("Dial after unpublish succeeded, want an error")
	}
}

func TestForwardTableRefusesBadRequests(t *testing.T) {
	table := &forwardTable{}
	err := table.publish("demo", control.PublishRequest{Address: "box"})
	if err == nil {
		t.Error("publish accepted a box address that is not an address")
	}
	taken, _ := net.Listen("tcp", "127.0.0.1:0")
	defer taken.Close()
	free := freePort(t)
	err = table.publish("demo", control.PublishRequest{
		Address: "127.0.0.1",
		Ports: []control.PortForward{{Host: free, Guest: 1},
			{Host: taken.Addr().(*net.TCPAddr).Port, Guest: 2}},
	})
	if err == nil {
		t.Fatal("publish accepted a taken port")
	}
	if connection, err := net.Dial("tcp",
		"127.0.0.1:"+strconv.Itoa(free)); err == nil {
		connection.Close()
		t.Error("a failed publish left a port open")
	}
}

func TestForwardTableRelaysOverVsockSocket(t *testing.T) {
	socketPath := filepath.Join(shortTempDir(t), "vsock.sock")
	vsockListener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer vsockListener.Close()

	go func() {
		for {
			conn, err := vsockListener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				reader := bufio.NewReader(c)
				portLine, err := reader.ReadString('\n')
				if err != nil || strings.TrimSpace(portLine) != "8123" {
					return
				}
				msg, _ := reader.ReadString('\n')
				_, _ = io.WriteString(c, "VSOCK:"+msg)
			}(conn)
		}
	}()

	hostPort := freePort(t)
	unconfigured := &forwardTable{}
	if err := unconfigured.publish("vz-demo", control.PublishRequest{
		VsockSocket: socketPath,
		Ports:       []control.PortForward{{Host: hostPort, Guest: 8123}},
	}); err == nil {
		t.Fatal("publish(vsock) without dialForward = nil, want an error")
	}

	table := &forwardTable{
		dialForward: func(ctx context.Context, path string, guestPort int) (net.Conn, error) {
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, "unix", path)
			if err != nil {
				return nil, err
			}
			if _, err := fmt.Fprintf(conn, "%d\n", guestPort); err != nil {
				conn.Close()
				return nil, err
			}
			return conn, nil
		},
	}
	if err := table.publish("vz-demo", control.PublishRequest{
		VsockSocket: socketPath,
		Ports:       []control.PortForward{{Host: hostPort, Guest: 8123}},
	}); err != nil {
		t.Fatalf("publish(vsock): %v", err)
	}
	defer table.unpublish("vz-demo")

	conn, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(hostPort))
	if err != nil {
		t.Fatalf("dial published port: %v", err)
	}
	_, _ = io.WriteString(conn, "ping\n")
	answer, err := bufio.NewReader(conn).ReadString('\n')
	conn.Close()
	if err != nil || answer != "VSOCK:ping\n" {
		t.Fatalf("vsock forward reply = %q, %v, want VSOCK:ping", answer, err)
	}
}
