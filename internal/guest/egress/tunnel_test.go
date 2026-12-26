package egress

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"prison/internal/broker/protocol"
	"prison/internal/policy"
	"prison/internal/splice"
)

func TestConnectRequestBytes(t *testing.T) {
	got := string(connectRequestWithProtocol(
		"example.test", 9000, "secret-token", ""))
	want := "CONNECT example.test:9000 HTTP/1.1\r\n" +
		"Host: example.test:9000\r\n" +
		"Proxy-Authorization: " + protocol.ProxyAuthorization("secret-token") +
		"\r\n\r\n"
	if got != want {
		t.Fatalf("connectRequestWithProtocol() = %q, want %q", got, want)
	}
	if !strings.Contains(got, "Basic cHJpc29uOnNlY3JldC10b2tlbg==") {
		t.Fatalf("connectRequestWithProtocol() = %q, want prison:token credentials",
			got)
	}
}

func TestReadConnectResponse(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader(
		"HTTP/1.1 200 Connection established\r\nX-Note: hi\r\n\r\npayload"))
	status, err := readConnectResponse(reader)
	if err != nil || status != 200 {
		t.Fatalf("readConnectResponse() = %d, %v, want 200, nil", status, err)
	}
	rest, _ := io.ReadAll(reader)
	if string(rest) != "payload" {
		t.Fatalf("bytes after head = %q, want payload", rest)
	}
	reader = bufio.NewReader(strings.NewReader("HTTP/1.0 407 Nope\r\n\r\n"))
	if status, err := readConnectResponse(reader); err != nil || status != 407 {
		t.Fatalf("readConnectResponse() = %d, %v, want 407, nil", status, err)
	}
	for _, bad := range []string{
		"", "hello\r\n\r\n", "HTTP/1.1 abc\r\n\r\n", "HTTP/1.1 200 OK\r\n",
		"HTTP/1.1 200 OK\r\n" + strings.Repeat("X: y\r\n", 5000) + "\r\n",
	} {
		reader = bufio.NewReader(strings.NewReader(bad))
		if _, err := readConnectResponse(reader); err == nil {
			t.Fatalf("readConnectResponse(%.30q) = nil, want an error", bad)
		}
	}
}

type fakeBroker struct {
	listener        net.Listener
	token           string
	upstreamAddress string
	allowedTarget   string
	refusalStatus   string
	seen            chan string
}

func startFakeBroker(t *testing.T, token, allowedTarget,
	upstreamAddress string) *fakeBroker {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	broker := &fakeBroker{
		listener:        listener,
		token:           token,
		upstreamAddress: upstreamAddress,
		allowedTarget:   allowedTarget,
		refusalStatus:   "403 Forbidden",
		seen:            make(chan string, 16),
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go broker.handle(conn)
		}
	}()
	return broker
}

func (b *fakeBroker) handle(conn net.Conn) {
	reader := bufio.NewReader(conn)
	requestLine, err := reader.ReadString('\n')
	if err != nil {
		conn.Close()
		return
	}
	authorized := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			conn.Close()
			return
		}
		if line == "\r\n" {
			break
		}
		name, value, _ := strings.Cut(strings.TrimRight(line, "\r\n"), ": ")
		if strings.EqualFold(name, "Proxy-Authorization") {
			token, ok := protocol.TokenFromProxyAuthorization(value)
			authorized = ok && token == b.token
		}
	}
	fields := strings.Fields(requestLine)
	target := ""
	if len(fields) >= 2 && fields[0] == "CONNECT" {
		target = fields[1]
	}
	b.seen <- target
	switch {
	case !authorized:
		_, _ = io.WriteString(conn, "HTTP/1.1 407 Proxy Authentication"+
			" Required\r\nContent-Length: 0\r\n\r\n")
		conn.Close()
	case target != b.allowedTarget:
		_, _ = io.WriteString(conn, "HTTP/1.1 "+b.refusalStatus+
			"\r\nContent-Length: 0\r\n\r\n")
		conn.Close()
	default:
		upstream, err := net.Dial("tcp4", b.upstreamAddress)
		if err != nil {
			_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
			conn.Close()
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established"+
			"\r\n\r\n")
		splice.Streams(conn, upstream, 10*time.Second)
	}
}

func startEchoServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				data, _ := io.ReadAll(conn)
				_, _ = conn.Write(append([]byte("echo:"), data...))
			}()
		}
	}()
	return listener.Addr().String()
}

func TestBrokerDialerConnect(t *testing.T) {
	echo := startEchoServer(t)
	broker := startFakeBroker(t, "tok", "example.test:9000", echo)
	dialer := &brokerDialer{
		brokerAddress: broker.listener.Addr().String(),
		token:         "tok",
		timeout:       5 * time.Second,
	}
	conn, err := dialer.connect(context.Background(), "example.test", 9000)
	if err != nil {
		t.Fatal(err)
	}
	if target := <-broker.seen; target != "example.test:9000" {
		t.Fatalf("broker target = %q, want example.test:9000", target)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	if err := splice.CloseWrite(conn); err != nil {
		t.Fatal(err)
	}
	answer, err := io.ReadAll(conn)
	conn.Close()
	if err != nil || string(answer) != "echo:ping" {
		t.Fatalf("read = %q, %v, want echo:ping", answer, err)
	}
	if _, err := dialer.connect(context.Background(), "other.test", 443); err ==
		nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("connect(other.test) = %v, want a 403 error", err)
	}
	<-broker.seen
	wrong := &brokerDialer{brokerAddress: dialer.brokerAddress,
		token: "bad", timeout: 5 * time.Second}
	if _, err := wrong.connect(context.Background(), "example.test", 9000); err ==
		nil || !strings.Contains(err.Error(), "407") {
		t.Fatalf("connect(bad token) = %v, want a 407 error", err)
	}
}

func TestTunnelHandle(t *testing.T) {
	echo := startEchoServer(t)
	broker := startFakeBroker(t, "tok", "example.test:9000", echo)
	patterns, _ := policy.ParseStrings([]string{"example.test:9000"})
	holder := newAllowListHolder()
	holder.replace(policy.NewAllowList(patterns))
	sentinels := newSentinelAllocator()
	sentinel, _ := sentinels.allocate("example.test")
	var destinationMutex sync.Mutex
	var destination netip.AddrPort
	server := &tunnel{
		sentinels:   sentinels,
		allowList:   holder,
		idleTimeout: 10 * time.Second,
		dialer: &brokerDialer{brokerAddress: broker.listener.Addr().String(),
			token: "tok", timeout: 5 * time.Second},
		destinationOf: func(*net.TCPConn) (netip.AddrPort, error) {
			destinationMutex.Lock()
			defer destinationMutex.Unlock()
			return destination, nil
		},
		logger: log.New(io.Discard, "", 0),
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() { _ = server.serve(listener) }()

	roundTrip := func(target netip.AddrPort) ([]byte, error) {
		destinationMutex.Lock()
		destination = target
		destinationMutex.Unlock()
		conn, err := net.Dial("tcp4", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = conn.Write([]byte("hello"))
		_ = conn.(*net.TCPConn).CloseWrite()
		return io.ReadAll(conn)
	}
	answer, err := roundTrip(netip.AddrPortFrom(sentinel, 9000))
	if err != nil || !bytes.Equal(answer, []byte("echo:hello")) {
		t.Fatalf("roundTrip(allowed) = %q, %v, want echo:hello", answer, err)
	}
	<-broker.seen
	answer, _ = roundTrip(netip.AddrPortFrom(sentinel, 9001))
	if len(answer) != 0 {
		t.Fatalf("roundTrip(refused) = %q, want empty", answer)
	}
	select {
	case target := <-broker.seen:
		t.Fatalf("broker target = %s, want none for a refused port", target)
	case <-time.After(200 * time.Millisecond):
	}
	answer, _ = roundTrip(netip.AddrPortFrom(
		netip.MustParseAddr("127.99.200.200"), 9000))
	if len(answer) != 0 {
		t.Fatalf("roundTrip(unknown sentinel) = %q, want empty", answer)
	}
	if !server.permitsTarget(protocol.BrokerHost, true, 12345) {
		t.Fatal("permitsTarget(broker, true, 12345) = false, want true")
	}
}

func TestTunnelHandleLiteralIP(t *testing.T) {
	echo := startEchoServer(t)
	ipBroker := startFakeBroker(t, "tok", "10.0.0.5:9000", echo)
	ipPatterns, _ := policy.ParseStrings([]string{"10.0.0.0/24:9000"})
	holder := newAllowListHolder()
	holder.replace(policy.NewAllowList(ipPatterns))
	server := &tunnel{
		sentinels:   newSentinelAllocator(),
		allowList:   holder,
		idleTimeout: 10 * time.Second,
		dialer: &brokerDialer{brokerAddress: ipBroker.listener.Addr().String(),
			token: "tok", timeout: 5 * time.Second},
		destinationOf: func(*net.TCPConn) (netip.AddrPort, error) {
			return netip.MustParseAddrPort("10.0.0.5:9000"), nil
		},
		logger: log.New(io.Discard, "", 0),
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() { _ = server.serve(listener) }()

	conn, err := net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = conn.Write([]byte("hello"))
	_ = conn.(*net.TCPConn).CloseWrite()
	answer, err := io.ReadAll(conn)
	if err != nil || !bytes.Equal(answer, []byte("echo:hello")) {
		t.Fatalf("literal IP read = %q, %v, want echo:hello", answer, err)
	}
	if target := <-ipBroker.seen; target != "10.0.0.5:9000" {
		t.Fatalf("broker literal IP target = %q, want 10.0.0.5:9000", target)
	}
}

func TestBrokerDialerHTTPClient(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != protocol.PathHosts {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, "example.com\n")
		}))
	defer upstream.Close()

	upstreamAddr := strings.TrimPrefix(upstream.URL, "http://")
	broker := startFakeBroker(t, "tok", protocol.BrokerHost+":80", upstreamAddr)
	dialer := &brokerDialer{
		brokerAddress: broker.listener.Addr().String(),
		token:         "tok",
		timeout:       5 * time.Second,
	}
	client := dialer.httpClient(3 * time.Second)
	if client.Timeout != 3*time.Second {
		t.Fatalf("Timeout = %v, want 3s", client.Timeout)
	}
	targetURL := "http://" + protocol.BrokerHost + protocol.PathHosts
	response, err := client.Get(targetURL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || string(body) != "example.com\n" {
		t.Fatalf("response = %d %q, want 200 example.com",
			response.StatusCode, body)
	}
	if target := <-broker.seen; target != protocol.BrokerHost+":80" {
		t.Fatalf("broker target = %q, want %s:80", target, protocol.BrokerHost)
	}
}
