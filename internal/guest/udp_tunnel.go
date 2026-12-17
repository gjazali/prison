package guest

import (
	"context"
	"io"
	"log"
	"net/netip"
	"sync"
	"time"

	"prison/internal/broker/protocol"
	"prison/internal/policy"
)

const (
	udpTunnelIdleTimeout = 60 * time.Second
	maxGuestUDPSessions  = 256
	udpSessionQueueDepth = 64
)

type udpFlowKey struct {
	client  netip.AddrPort
	origDst netip.AddrPort
}

type udpSession struct {
	outbound chan []byte
}

// udpTunnel relays UDP datagrams intercepted by TPROXY to the broker over
// framed CONNECT sessions and injects replies with the original destination
// as the source address.
type udpTunnel struct {
	sentinels   *sentinelAllocator
	allowList   *allowListHolder
	dialer      *brokerDialer
	idleTimeout time.Duration
	maxSessions int
	openReply   func(origDst, client netip.AddrPort) (io.WriteCloser, error)
	logger      *log.Logger

	mutex    sync.Mutex
	sessions map[udpFlowKey]*udpSession
}

func (t *udpTunnel) effectiveIdleTimeout() time.Duration {
	if t.idleTimeout > 0 {
		return t.idleTimeout
	}
	return udpTunnelIdleTimeout
}

func (t *udpTunnel) effectiveDialTimeout() time.Duration {
	if t.dialer != nil && t.dialer.timeout > 0 {
		return t.dialer.timeout
	}
	return brokerDialTimeout
}

func (t *udpTunnel) effectiveMaxSessions() int {
	if t.maxSessions > 0 {
		return t.maxSessions
	}
	return maxGuestUDPSessions
}

func (t *udpTunnel) permitsTarget(target string, isSentinel bool, port int) bool {
	if isSentinel && protocol.InZone(target) {
		return false
	}
	return t.allowList.Current().AllowsProtocol(target, port, policy.ProtocolUDP).Allowed
}

func (t *udpTunnel) handlePacket(clientAddr, origDst netip.AddrPort, payload []byte) {
	target, isSentinel, ok := resolveTunnelTarget(t.sentinels, origDst)
	if !ok {
		t.logger.Printf("udp-tunnel: no name for %s", origDst)
		return
	}
	port := int(origDst.Port())
	if !t.permitsTarget(target, isSentinel, port) {
		t.logger.Printf("udp-tunnel: %s:%d/udp is not in the allowlist", target, port)
		return
	}

	packet := append([]byte(nil), payload...)
	key := udpFlowKey{
		client:  netip.AddrPortFrom(clientAddr.Addr().Unmap(), clientAddr.Port()),
		origDst: netip.AddrPortFrom(origDst.Addr().Unmap(), origDst.Port()),
	}

	t.mutex.Lock()
	if t.sessions == nil {
		t.sessions = map[udpFlowKey]*udpSession{}
	}
	session, exists := t.sessions[key]
	if !exists {
		if len(t.sessions) >= t.effectiveMaxSessions() {
			t.mutex.Unlock()
			t.logger.Printf("udp-tunnel: reached limit of %d active UDP sessions",
				t.effectiveMaxSessions())
			return
		}
		session = &udpSession{outbound: make(chan []byte, udpSessionQueueDepth)}
		t.sessions[key] = session
		session.outbound <- packet
		t.mutex.Unlock()
		go t.runSession(key, session, target, port)
		return
	}
	t.mutex.Unlock()

	select {
	case session.outbound <- packet:
	default:
	}
}

func (t *udpTunnel) runSession(key udpFlowKey, session *udpSession, target string, port int) {
	defer t.removeSession(key, session)

	dialTimeout := t.effectiveDialTimeout()
	dialCtx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	upstream, err := t.dialer.connectUDP(dialCtx, target, port)
	cancel()
	if err != nil {
		t.logger.Printf("udp-tunnel: %s:%d/udp: %v", target, port, err)
		return
	}
	defer upstream.Close()

	reply, err := t.openReply(key.origDst, key.client)
	if err != nil {
		t.logger.Printf("udp-tunnel: cannot open reply socket for %s: %v", key.origDst, err)
		return
	}
	defer reply.Close()

	timeout := t.effectiveIdleTimeout()
	activity := make(chan struct{}, 1)
	touch := func() {
		select {
		case activity <- struct{}{}:
		default:
		}
	}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buffer := make([]byte, protocol.MaxDatagramBytes)
		for {
			payload, err := protocol.ReadDatagram(upstream, buffer)
			if err != nil {
				return
			}
			touch()
			if _, err := reply.Write(payload); err != nil {
				return
			}
		}
	}()

	stopReader := func() {
		upstream.Close()
		reply.Close()
		<-readerDone
	}

	idle := time.NewTimer(timeout)
	defer idle.Stop()
	for {
		select {
		case <-readerDone:
			return
		case <-activity:
			idle.Reset(timeout)
		case <-idle.C:
			stopReader()
			return
		case packet := <-session.outbound:
			idle.Reset(timeout)
			_ = upstream.SetWriteDeadline(time.Now().Add(dialTimeout))
			if err := protocol.WriteDatagram(upstream, packet); err != nil {
				stopReader()
				return
			}
		}
	}
}

func (t *udpTunnel) removeSession(key udpFlowKey, session *udpSession) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	if t.sessions[key] == session {
		delete(t.sessions, key)
	}
}
