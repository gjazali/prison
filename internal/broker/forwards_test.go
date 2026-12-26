package broker

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

func TestForwardTableRejectsInvalidPortsAndPreservesExisting(t *testing.T) {
	cases := []struct {
		name  string
		ports []control.PortForward
	}{
		{"zero host", []control.PortForward{{Host: 0, Guest: 80}}},
		{"high host", []control.PortForward{{Host: 65536, Guest: 80}}},
		{"zero guest", []control.PortForward{{Host: 8080, Guest: 0}}},
		{"high guest", []control.PortForward{{Host: 8080, Guest: 65536}}},
		{
			"duplicate host",
			[]control.PortForward{
				{Host: 8080, Guest: 80},
				{Host: 8080, Guest: 81},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			table := &forwardTable{}
			err := table.publish("demo", control.PublishRequest{
				Address: "127.0.0.1",
				Ports:   tc.ports,
			})
			if err == nil {
				t.Fatalf("publish(%s) = nil, want error", tc.name)
			}
		})
	}

	b := &Broker{}
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/publish/demo",
		strings.NewReader(`{"address":"127.0.0.1","ports":[{"host":0,"guest":80}]}`))
	req.SetPathValue("box", "demo")
	b.handlePublish(recorder, req)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("handlePublish(bad port) status = %d, want 400", recorder.Code)
	}

	hostPort := freePort(t)
	table := &forwardTable{}
	defer table.closeAll()
	if err := table.publish("demo", control.PublishRequest{
		Address: "127.0.0.1",
		Ports:   []control.PortForward{{Host: hostPort, Guest: 80}},
	}); err != nil {
		t.Fatalf("initial publish: %v", err)
	}
	if err := table.publish("demo", control.PublishRequest{
		Address: "127.0.0.1",
		Ports:   []control.PortForward{{Host: 0, Guest: 80}},
	}); err == nil {
		t.Fatal("invalid publish succeeded, want error")
	}
	table.mutex.Lock()
	remaining := len(table.byBox["demo"])
	table.mutex.Unlock()
	if remaining != 1 {
		t.Fatalf("remaining listeners after invalid publish = %d, want 1",
			remaining)
	}
}

func TestForwardTableConcurrentPublishAndCloseAll(t *testing.T) {
	table := &forwardTable{}
	hostPort := freePort(t)
	published := make(chan struct{})
	var publishedOnce sync.Once
	var group sync.WaitGroup
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			for range 10 {
				if err := table.publish("demo", control.PublishRequest{
					Address: "127.0.0.1",
					Ports:   []control.PortForward{{Host: hostPort, Guest: 80}},
				}); err == nil {
					publishedOnce.Do(func() { close(published) })
				}
				table.unpublish("demo")
			}
		}()
	}
	<-published
	table.closeAll()
	group.Wait()

	table.mutex.Lock()
	left := len(table.byBox)
	table.mutex.Unlock()
	if left != 0 {
		t.Fatalf("byBox has %d entries after closeAll, want 0", left)
	}
	probe, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(hostPort))
	if err != nil {
		t.Fatalf("port %d stayed bound after closeAll: %v", hostPort, err)
	}
	probe.Close()
	if err := table.publish("demo", control.PublishRequest{
		Address: "127.0.0.1",
		Ports:   []control.PortForward{{Host: hostPort, Guest: 80}},
	}); err == nil {
		t.Fatal("publish after closeAll succeeded, want error")
	}
}
