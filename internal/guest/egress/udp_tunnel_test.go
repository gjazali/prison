package egress

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"prison/internal/broker/protocol"
	"prison/internal/policy"
)

type channelWriteCloser struct {
	replies chan []byte
}

func (c *channelWriteCloser) Write(p []byte) (int, error) {
	c.replies <- append([]byte(nil), p...)
	return len(p), nil
}

func (c *channelWriteCloser) Close() error {
	return nil
}

func startFakeUDPBroker(t *testing.T, expectedTarget string) (func(ctx context.Context) (net.Conn, error), <-chan string) {
	t.Helper()
	seen := make(chan string, 8)
	dial := func(ctx context.Context) (net.Conn, error) {
		clientSide, serverSide := net.Pipe()
		go func() {
			defer serverSide.Close()
			reader := bufio.NewReader(serverSide)
			requestLine, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			var protoHeader string
			for {
				line, err := reader.ReadString('\n')
				if err != nil || line == "\r\n" {
					break
				}
				name, value, _ := strings.Cut(strings.TrimRight(line, "\r\n"), ": ")
				if strings.EqualFold(name, protocol.HeaderProtocol) {
					protoHeader = value
				}
			}
			fields := strings.Fields(requestLine)
			target := ""
			if len(fields) >= 2 {
				target = fields[1]
			}
			seen <- protoHeader + ":" + target
			if protoHeader != protocol.ProtocolUDP || target != expectedTarget {
				_, _ = io.WriteString(serverSide, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
				return
			}
			_, _ = io.WriteString(serverSide, "HTTP/1.1 200 Connection Established\r\n\r\n")
			buf := make([]byte, 1024)
			for {
				pkt, err := protocol.ReadDatagram(reader, buf)
				if err != nil {
					return
				}
				if err := protocol.WriteDatagram(serverSide, append([]byte("reply:"), pkt...)); err != nil {
					return
				}
			}
		}()
		return clientSide, nil
	}
	return dial, seen
}

func TestUDPTunnelRelaysSentinelAndLiteralIP(t *testing.T) {
	sentinels := newSentinelAllocator()
	sentinelAddr, _ := sentinels.allocate("time.example.test")
	patterns, err := policy.ParseStrings([]string{
		"time.example.test:123/udp",
		"10.0.0.0/24:53/udp",
		"tcp-only.example.test:443",
	})
	if err != nil {
		t.Fatal(err)
	}
	holder := newAllowListHolder()
	holder.replace(policy.NewAllowList(patterns))

	dial, seen := startFakeUDPBroker(t, "time.example.test:123")
	replies := make(chan []byte, 4)
	tunnelServer := &udpTunnel{
		sentinels:   sentinels,
		allowList:   holder,
		idleTimeout: 500 * time.Millisecond,
		dialer: &brokerDialer{
			brokerAddress: "pipe",
			token:         "tok",
			timeout:       2 * time.Second,
			dial:          dial,
		},
		openReply: func(origDst, client netip.AddrPort) (io.WriteCloser, error) {
			return &channelWriteCloser{replies: replies}, nil
		},
		logger: log.New(io.Discard, "", 0),
	}

	clientAddr := netip.MustParseAddrPort("127.0.0.1:41234")
	origDst := netip.AddrPortFrom(sentinelAddr, 123)
	tunnelServer.handlePacket(clientAddr, origDst, []byte("hello"))

	select {
	case got := <-seen:
		if got != "udp:time.example.test:123" {
			t.Fatalf("broker saw %q, want udp:time.example.test:123", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for broker CONNECT")
	}
	select {
	case reply := <-replies:
		if !bytes.Equal(reply, []byte("reply:hello")) {
			t.Fatalf("reply = %q, want reply:hello", reply)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for UDP reply")
	}

	// Disallowed TCP-only host must be dropped before dialing the broker.
	tcpOnlyAddr, _ := sentinels.allocate("tcp-only.example.test")
	tunnelServer.handlePacket(clientAddr, netip.AddrPortFrom(tcpOnlyAddr, 443), []byte("nope"))
	// Unallocated sentinel must also be dropped.
	tunnelServer.handlePacket(clientAddr, netip.MustParseAddrPort("127.99.200.200:123"), []byte("nope"))
	select {
	case unexpected := <-seen:
		t.Fatalf("broker unexpectedly received %q", unexpected)
	case <-time.After(150 * time.Millisecond):
	}

	// Literal CIDR target works when allowed.
	ipDial, ipSeen := startFakeUDPBroker(t, "10.0.0.7:53")
	ipReplies := make(chan []byte, 4)
	ipTunnel := &udpTunnel{
		sentinels:   sentinels,
		allowList:   holder,
		idleTimeout: 500 * time.Millisecond,
		dialer: &brokerDialer{
			brokerAddress: "pipe",
			token:         "tok",
			timeout:       2 * time.Second,
			dial:          ipDial,
		},
		openReply: func(origDst, client netip.AddrPort) (io.WriteCloser, error) {
			return &channelWriteCloser{replies: ipReplies}, nil
		},
		logger: log.New(io.Discard, "", 0),
	}
	ipTunnel.handlePacket(clientAddr, netip.MustParseAddrPort("10.0.0.7:53"), []byte("dns"))
	select {
	case got := <-ipSeen:
		if got != "udp:10.0.0.7:53" {
			t.Fatalf("broker saw %q, want udp:10.0.0.7:53", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for literal IP UDP CONNECT")
	}
	select {
	case reply := <-ipReplies:
		if !bytes.Equal(reply, []byte("reply:dns")) {
			t.Fatalf("reply = %q, want reply:dns", reply)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for literal IP UDP reply")
	}
}

func TestConnectRequestWithProtocol(t *testing.T) {
	got := string(connectRequestWithProtocol("2001:db8::1", 53, "tok", protocol.ProtocolUDP))
	want := "CONNECT [2001:db8::1]:53 HTTP/1.1\r\n" +
		"Host: [2001:db8::1]:53\r\n" +
		"Proxy-Authorization: " + protocol.ProxyAuthorization("tok") + "\r\n" +
		"X-Prison-Protocol: udp\r\n\r\n"
	if got != want {
		t.Fatalf("connectRequestWithProtocol() = %q, want %q", got, want)
	}
}
