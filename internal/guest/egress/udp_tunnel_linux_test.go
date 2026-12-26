//go:build linux

package egress

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func buildControlMessage(level, msgType int32, data []byte) []byte {
	hdrLen := unix.CmsgSpace(len(data))
	buf := make([]byte, hdrLen)
	hdr := (*unix.Cmsghdr)(unsafe.Pointer(&buf[0]))
	hdr.Level = level
	hdr.Type = msgType
	hdr.SetLen(unix.CmsgLen(len(data)))
	copy(buf[unix.CmsgLen(0):], data)
	return buf
}

func TestParseOrigDstFromOOB(t *testing.T) {
	v4 := make([]byte, 16)
	binary.LittleEndian.PutUint16(v4[0:2], unix.AF_INET)
	binary.BigEndian.PutUint16(v4[2:4], 53)
	copy(v4[4:8], []byte{1, 1, 1, 1})
	gotV4, err := parseOrigDstFromOOB(buildControlMessage(unix.SOL_IP, unix.IP_ORIGDSTADDR, v4))
	if err != nil {
		t.Fatalf("parseOrigDstFromOOB(v4): %v", err)
	}
	wantV4 := netip.MustParseAddrPort("1.1.1.1:53")
	if gotV4 != wantV4 {
		t.Fatalf("got %s, want %s", gotV4, wantV4)
	}

	v6 := make([]byte, 28)
	binary.LittleEndian.PutUint16(v6[0:2], unix.AF_INET6)
	binary.BigEndian.PutUint16(v6[2:4], 443)
	ip6 := netip.MustParseAddr("2606:4700:4700::1111").As16()
	copy(v6[8:24], ip6[:])
	gotV6, err := parseOrigDstFromOOB(buildControlMessage(unix.SOL_IPV6, unix.IPV6_ORIGDSTADDR, v6))
	if err != nil {
		t.Fatalf("parseOrigDstFromOOB(v6): %v", err)
	}
	wantV6 := netip.MustParseAddrPort("[2606:4700:4700::1111]:443")
	if gotV6 != wantV6 {
		t.Fatalf("got %s, want %s", gotV6, wantV6)
	}
}
