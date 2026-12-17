//go:build linux

package guest

import (
	"context"
	"encoding/binary"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"prison/internal/broker/protocol"
)

// originalDestination returns the address that the client dialed
// before the firewall redirected the connection.
func originalDestination(conn *net.TCPConn) (netip.AddrPort, error) {
	if isIPv6TCPConn(conn) {
		var sockaddr unix.RawSockaddrInet6
		if err := getOriginalDstOption(conn, unix.SOL_IPV6,
			unsafe.Pointer(&sockaddr), uint32(unsafe.Sizeof(sockaddr))); err != nil {
			return netip.AddrPort{}, err
		}
		port := networkUint16(sockaddr.Port)
		return netip.AddrPortFrom(netip.AddrFrom16(sockaddr.Addr).Unmap(), port), nil
	}
	var sockaddr unix.RawSockaddrInet4
	if err := getOriginalDstOption(conn, unix.SOL_IP,
		unsafe.Pointer(&sockaddr), uint32(unsafe.Sizeof(sockaddr))); err != nil {
		return netip.AddrPort{}, err
	}
	port := networkUint16(sockaddr.Port)
	return netip.AddrPortFrom(netip.AddrFrom4(sockaddr.Addr), port), nil
}

func isIPv6TCPConn(conn *net.TCPConn) bool {
	addr, ok := conn.LocalAddr().(*net.TCPAddr)
	return ok && addr.IP.To4() == nil
}

func getOriginalDstOption(conn *net.TCPConn, level uintptr,
	dest unsafe.Pointer, size uint32) error {
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var optionErr error
	controlErr := rawConn.Control(func(descriptor uintptr) {
		_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, descriptor,
			level, unix.SO_ORIGINAL_DST,
			uintptr(dest), uintptr(unsafe.Pointer(&size)), 0)
		if errno != 0 {
			optionErr = errno
		}
	})
	if controlErr != nil {
		return controlErr
	}
	return optionErr
}

func networkUint16(raw uint16) uint16 {
	bytes := (*[2]byte)(unsafe.Pointer(&raw))[:]
	return binary.BigEndian.Uint16(bytes)
}

// bypassMarkControl marks outbound `prison-guest` sockets so firewall
// redirect and TPROXY rules skip them.
func bypassMarkControl(_, _ string, rawConn syscall.RawConn) error {
	var setErr error
	if err := rawConn.Control(func(descriptor uintptr) {
		setErr = unix.SetsockoptInt(int(descriptor), unix.SOL_SOCKET, unix.SO_MARK, bypassMark)
	}); err != nil {
		return err
	}
	return setErr
}

func (d *brokerDialer) httpClient(timeout time.Duration) *http.Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network,
			address string) (net.Conn, error) {
			return d.connect(ctx, protocol.BrokerHost, 80)
		},
		DisableKeepAlives: true,
	}
	return &http.Client{Transport: transport, Timeout: timeout}
}
