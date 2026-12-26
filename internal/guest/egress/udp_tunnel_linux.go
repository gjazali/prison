//go:build linux

package egress

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"syscall"

	"golang.org/x/sys/unix"

	"prison/internal/broker/protocol"
)

type transparentSocketOptions struct {
	ipv6        bool
	reusePort   bool
	recvOrigDst bool
	markBypass  bool
}

func applyTransparentSocketOptions(
	options transparentSocketOptions,
) func(string, string, syscall.RawConn) error {
	return func(_, _ string, rawConn syscall.RawConn) error {
		var optErr error
		if err := rawConn.Control(func(descriptor uintptr) {
			optErr = configureTransparentFD(int(descriptor), options)
		}); err != nil {
			return err
		}
		return optErr
	}
}

func configureTransparentFD(fd int, options transparentSocketOptions) error {
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		return err
	}
	if options.reusePort {
		if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
			return err
		}
	}
	level := unix.SOL_IP
	transparentOpt := unix.IP_TRANSPARENT
	origDstOpt := unix.IP_RECVORIGDSTADDR
	if options.ipv6 {
		level = unix.SOL_IPV6
		transparentOpt = unix.IPV6_TRANSPARENT
		origDstOpt = unix.IPV6_RECVORIGDSTADDR
	}
	if err := unix.SetsockoptInt(fd, level, transparentOpt, 1); err != nil {
		return err
	}
	if options.recvOrigDst {
		if err := unix.SetsockoptInt(fd, level, origDstOpt, 1); err != nil {
			return err
		}
	}
	if options.markBypass {
		return unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_MARK, bypassMark)
	}
	return nil
}

func listenTProxyUDP(network, address string) (*net.UDPConn, error) {
	config := net.ListenConfig{
		Control: applyTransparentSocketOptions(transparentSocketOptions{
			ipv6:        network == "udp6",
			recvOrigDst: true,
		}),
	}
	packetConn, err := config.ListenPacket(context.Background(), network, address)
	if err != nil {
		return nil, err
	}
	udpConn, ok := packetConn.(*net.UDPConn)
	if !ok {
		packetConn.Close()
		return nil, fmt.Errorf("unexpected UDP listener type %T", packetConn)
	}
	return udpConn, nil
}

func openTransparentReply(origDst, clientAddr netip.AddrPort) (io.WriteCloser, error) {
	network := "udp4"
	isV6 := origDst.Addr().Is6()
	if isV6 {
		network = "udp6"
	}
	dialer := net.Dialer{
		LocalAddr: net.UDPAddrFromAddrPort(origDst),
		Control: applyTransparentSocketOptions(transparentSocketOptions{
			ipv6:       isV6,
			reusePort:  true,
			markBypass: true,
		}),
	}
	return dialer.Dial(network, clientAddr.String())
}

func parseOrigDstFromOOB(oob []byte) (netip.AddrPort, error) {
	messages, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return netip.AddrPort{}, err
	}
	for _, msg := range messages {
		if msg.Header.Level == unix.SOL_IP && msg.Header.Type == unix.IP_ORIGDSTADDR {
			if len(msg.Data) < 8 {
				return netip.AddrPort{}, errors.New("short IPv4 original destination control message")
			}
			port := binary.BigEndian.Uint16(msg.Data[2:4])
			var addrBytes [4]byte
			copy(addrBytes[:], msg.Data[4:8])
			return netip.AddrPortFrom(netip.AddrFrom4(addrBytes), port), nil
		}
		if msg.Header.Level == unix.SOL_IPV6 && msg.Header.Type == unix.IPV6_ORIGDSTADDR {
			if len(msg.Data) < 24 {
				return netip.AddrPort{}, errors.New("short IPv6 original destination control message")
			}
			port := binary.BigEndian.Uint16(msg.Data[2:4])
			var addrBytes [16]byte
			copy(addrBytes[:], msg.Data[8:24])
			addr := netip.AddrFrom16(addrBytes).Unmap()
			return netip.AddrPortFrom(addr, port), nil
		}
	}
	return netip.AddrPort{}, errors.New("missing original destination control message")
}

func (t *udpTunnel) serveUDP(conn *net.UDPConn) error {
	payload := make([]byte, protocol.MaxDatagramBytes)
	oob := make([]byte, 256)
	for {
		n, oobn, _, clientAddr, err := conn.ReadMsgUDPAddrPort(payload, oob)
		if err != nil {
			return fmt.Errorf("cannot read TPROXY UDP datagrams: %w", err)
		}
		origDst, err := parseOrigDstFromOOB(oob[:oobn])
		if err != nil {
			t.logger.Printf("udp-tunnel: %v", err)
			continue
		}
		t.handlePacket(clientAddr, origDst, payload[:n])
	}
}
