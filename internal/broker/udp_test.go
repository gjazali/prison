package broker

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/protocol"
	"prison/internal/vault"
)

func startUDPEchoServer(t *testing.T) (string, int) {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			n, peer, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = conn.WriteTo(append([]byte("udp:"), buf[:n]...), peer)
		}
	}()
	addr := conn.LocalAddr().(*net.UDPAddr)
	return addr.IP.String(), addr.Port
}

func TestConnectUDPRelay(t *testing.T) {
	ip, port := startUDPEchoServer(t)
	h := newHarness(t, func(h *harness, options *Options) {
		h.setEgressAllow(fmt.Sprintf("%s:%d/udp", ip, port))
	})
	target := net.JoinHostPort(ip, fmt.Sprintf("%d", port))
	resp, conn := h.rawConnectProtocol(target, h.token, protocol.ProtocolUDP)
	defer resp.Body.Close()
	if conn == nil {
		t.Fatalf("CONNECT UDP failed with status %d", resp.StatusCode)
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := protocol.WriteDatagram(conn, []byte("ping")); err != nil {
		t.Fatalf("WriteDatagram: %v", err)
	}
	reply, err := protocol.ReadDatagram(conn, make([]byte, 128))
	if err != nil {
		t.Fatalf("ReadDatagram: %v", err)
	}
	if string(reply) != "udp:ping" {
		t.Fatalf("reply = %q, want udp:ping", reply)
	}
	conn.Close()

	entry := h.waitForEntry(brokerlog.KindEgress, func(entry brokerlog.Entry) bool {
		return entry.Outcome == outcomeAllowed && entry.Protocol == protocol.ProtocolUDP
	})
	if entry.Port != port || entry.Bytes == 0 {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestConnectUDPDenials(t *testing.T) {
	h := newHarness(t, func(h *harness, options *Options) {
		h.setEgressAllow("tcp-only.example", "udp-known.example:123/udp")
	})

	resp, _ := h.rawConnectProtocol("tcp-only.example:443", h.token, protocol.ProtocolUDP)
	expectRefusal(t, resp, http.StatusForbidden,
		`tcp-only.example is not allowed over udp. Add "tcp-only.example:443/udp"`)
	resp.Body.Close()

	resp, _ = h.rawConnectProtocol("udp-known.example:53", h.token, protocol.ProtocolUDP)
	expectRefusal(t, resp, http.StatusForbidden,
		`udp-known.example is not allowed on UDP port 53. Add "udp-known.example:53/udp"`)
	resp.Body.Close()

	resp, _ = h.rawConnectProtocol(protocol.BrokerHost+":80", h.token, protocol.ProtocolUDP)
	expectRefusal(t, resp, http.StatusForbidden,
		"internal host broker.prison.internal does not accept UDP")
	resp.Body.Close()

	resp, _ = h.rawConnectProtocol("tcp-only.example:443", h.token, "sctp")
	expectRefusal(t, resp, http.StatusBadRequest,
		`unsupported X-Prison-Protocol value "sctp"`)
	resp.Body.Close()

	resp, _ = h.rawConnectProtocol("udp-known.example", h.token, protocol.ProtocolUDP)
	expectRefusal(t, resp, http.StatusBadRequest,
		`"udp-known.example" is not a valid host:port`)
	resp.Body.Close()

	h.waitForEntry(brokerlog.KindEgress, func(entry brokerlog.Entry) bool {
		return entry.Outcome == outcomeDeniedProtocol && entry.Protocol == protocol.ProtocolUDP
	})
}

func TestConnectUDPBlockedOnInterceptedRoute(t *testing.T) {
	h := newHarness(t, func(h *harness, options *Options) {
		h.setEgressAllow("api.secret.example:443/any")
		h.createVault(routeSecret("api", "api.secret.example", vault.RouteSpec{
			Header: "Authorization", Prefix: "Bearer ", Intercept: true,
		}))
		h.grant("api")
	})
	h.unlock()
	resp, _ := h.rawConnectProtocol("api.secret.example:443", h.token, protocol.ProtocolUDP)
	expectRefusal(t, resp, http.StatusForbidden,
		"UDP is not allowed on intercepted host api.secret.example:443")
	resp.Body.Close()
}

func TestRestrictedHostAddressesBlocked(t *testing.T) {
	h := newHarness(t, func(h *harness, options *Options) {
		options.AllowLoopbackEgress = false
		h.setEgressAllow("0.0.0.0/0:*/any", "[::/0]:*/any")
	})

	targets := []struct {
		target string
		host   string
		proto  string
	}{
		{"127.0.0.1:8080", "127.0.0.1", ""},
		{"127.0.0.1:53", "127.0.0.1", protocol.ProtocolUDP},
		{"169.254.169.254:80", "169.254.169.254", ""},
		{"0.0.0.0:80", "0.0.0.0", ""},
		{"[::1]:8080", "::1", ""},
		{"[::1]:53", "::1", protocol.ProtocolUDP},
		{"[fe80::1]:80", "fe80::1", ""},
		{"[::]:80", "::", ""},
	}
	for _, tc := range targets {
		resp, conn := h.rawConnectProtocol(tc.target, h.token, tc.proto)
		if conn != nil {
			conn.Close()
			t.Fatalf("CONNECT %s (%s) succeeded, want 403", tc.target, tc.proto)
		}
		expectRefusal(t, resp, http.StatusForbidden,
			fmt.Sprintf("egress to restricted host address %s is not allowed", tc.host))
		resp.Body.Close()
	}

	// Absolute HTTP URI to loopback must also be rejected.
	authorization := "Proxy-Authorization: " + protocol.ProxyAuthorization(h.token) + "\r\n"
	resp, conn, _ := h.rawRequest("GET http://127.0.0.1:8080/ HTTP/1.1\r\nHost: 127.0.0.1:8080\r\n" +
		authorization + "\r\n")
	expectRefusal(t, resp, http.StatusForbidden,
		"egress to restricted host address 127.0.0.1 is not allowed")
	conn.Close()

	// Hostname resolving to loopback on absolute HTTP URI must return 403.
	h.setEgressAllow("0.0.0.0/0:*/any", "[::/0]:*/any", "localhost:8080")
	if err := h.client.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	resp, conn, _ = h.rawRequest("GET http://localhost:8080/ HTTP/1.1\r\nHost: localhost:8080\r\n" +
		authorization + "\r\n")
	expectRefusal(t, resp, http.StatusForbidden,
		"egress to restricted host address is not allowed")
	conn.Close()

	entry := h.waitForEntry(brokerlog.KindEgress, func(entry brokerlog.Entry) bool {
		return entry.Outcome == outcomeDeniedRestricted && strings.Contains(entry.Host, "localhost")
	})
	if entry.Status != http.StatusForbidden {
		t.Fatalf("entry = %+v", entry)
	}
}
