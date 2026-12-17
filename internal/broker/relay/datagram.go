package relay

import (
	"net"
	"sync"
	"sync/atomic"
	"time"

	"prison/internal/broker/protocol"
)

// SpliceDatagrams relays length-prefixed UDP datagrams between `stream`
// and `upstream` until either side closes or both stay idle for
// `idleTimeout`.
func SpliceDatagrams(stream, upstream net.Conn, idleTimeout time.Duration) int64 {
	activity := &tunnelActivity{}
	activity.touch()
	done := make(chan struct{})
	if idleTimeout > 0 {
		go watchIdle(done, activity, idleTimeout, stream, upstream)
	}

	var moved atomic.Int64
	var waitGroup sync.WaitGroup
	waitGroup.Add(2)

	go func() {
		defer waitGroup.Done()
		moved.Add(relayStreamToUDP(upstream, stream, activity))
		stream.Close()
		upstream.Close()
	}()

	go func() {
		defer waitGroup.Done()
		moved.Add(relayUDPToStream(stream, upstream, activity))
		stream.Close()
		upstream.Close()
	}()

	waitGroup.Wait()
	close(done)
	stream.Close()
	upstream.Close()
	return moved.Load()
}

// watchIdle closes both ends after `idleTimeout` with no traffic so that
// framed reads on `stream` are never interrupted mid-frame while active.
func watchIdle(done <-chan struct{}, activity *tunnelActivity,
	idleTimeout time.Duration, stream, upstream net.Conn) {
	timer := time.NewTimer(idleTimeout)
	defer timer.Stop()
	for {
		select {
		case <-done:
			return
		case <-timer.C:
			remaining := idleTimeout - activity.idleFor()
			if remaining <= 0 {
				stream.Close()
				upstream.Close()
				return
			}
			timer.Reset(remaining)
		}
	}
}

func relayStreamToUDP(upstream, stream net.Conn, activity *tunnelActivity) int64 {
	buffer := make([]byte, protocol.MaxDatagramBytes)
	var copied int64
	for {
		payload, err := protocol.ReadDatagram(stream, buffer)
		if err != nil {
			return copied
		}
		activity.touch()
		if _, err := upstream.Write(payload); err != nil {
			return copied
		}
		copied += int64(len(payload))
	}
}

func relayUDPToStream(stream, upstream net.Conn, activity *tunnelActivity) int64 {
	buffer := make([]byte, protocol.MaxDatagramBytes)
	var copied int64
	for {
		count, err := upstream.Read(buffer)
		if err != nil {
			return copied
		}
		activity.touch()
		if err := protocol.WriteDatagram(stream, buffer[:count]); err != nil {
			return copied
		}
		copied += int64(count)
	}
}
