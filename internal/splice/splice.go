package splice

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"prison/internal/broker/protocol"
)

const streamBufferBytes = 32 * 1024

type Activity struct {
	started        time.Time
	lastOffsetNano atomic.Int64
}

func NewActivity() *Activity {
	return &Activity{started: time.Now()}
}

func (a *Activity) Touch() {
	a.lastOffsetNano.Store(int64(time.Since(a.started)))
}

func (a *Activity) IdleFor() time.Duration {
	idle := time.Since(a.started) - time.Duration(a.lastOffsetNano.Load())
	if idle < 0 {
		return 0
	}
	return idle
}

// WatchIdle calls `onIdle` once `activity` stays idle for `idleTimeout`, or
// stops when `done` closes.
func WatchIdle(done <-chan struct{}, activity *Activity,
	idleTimeout time.Duration, onIdle func()) {
	if idleTimeout <= 0 {
		return
	}
	timer := time.NewTimer(idleTimeout)
	defer timer.Stop()
	for {
		select {
		case <-done:
			return
		case <-timer.C:
			remaining := idleTimeout - activity.IdleFor()
			if remaining <= 0 {
				onIdle()
				return
			}
			timer.Reset(remaining)
		}
	}
}

// Streams copies bytes in both directions between `client` and `upstream`
// until both halves reach EOF, an error occurs, or both stay idle for
// `idleTimeout`.
func Streams(client, upstream net.Conn, idleTimeout time.Duration) int64 {
	activity := NewActivity()
	var moved atomic.Int64
	var waitGroup sync.WaitGroup
	copyDirection := func(destination, source net.Conn) {
		defer waitGroup.Done()
		count, clean := copyWithIdleTimeout(destination, source, idleTimeout,
			activity)
		moved.Add(count)
		if clean {
			_ = CloseWrite(destination)
			return
		}
		client.Close()
		upstream.Close()
	}
	waitGroup.Add(2)
	go copyDirection(upstream, client)
	go copyDirection(client, upstream)
	waitGroup.Wait()
	client.Close()
	upstream.Close()
	return moved.Load()
}

// copyWithIdleTimeout treats the tunnel as idle only when neither direction
// moves bytes.
func copyWithIdleTimeout(destination io.Writer, source net.Conn,
	idleTimeout time.Duration, activity *Activity) (int64, bool) {
	buffer := make([]byte, streamBufferBytes)
	var copied int64
	for {
		if idleTimeout > 0 {
			remaining := idleTimeout - activity.IdleFor()
			if remaining <= 0 {
				return copied, false
			}
			_ = source.SetReadDeadline(time.Now().Add(remaining))
		}
		count, err := source.Read(buffer)
		if count > 0 {
			activity.Touch()
			if _, writeErr := destination.Write(buffer[:count]); writeErr != nil {
				return copied, false
			}
			copied += int64(count)
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			return copied, true
		}
		if idleTimeout > 0 && isTimeout(err) && activity.IdleFor() < idleTimeout {
			continue
		}
		return copied, false
	}
}

func isTimeout(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}

// Datagrams relays length-prefixed UDP datagrams between `stream` and
// `upstream` until either side closes or both stay idle for `idleTimeout`.
func Datagrams(stream, upstream net.Conn, idleTimeout time.Duration) int64 {
	activity := NewActivity()
	done := make(chan struct{})
	if idleTimeout > 0 {
		go WatchIdle(done, activity, idleTimeout, func() {
			stream.Close()
			upstream.Close()
		})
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

func relayStreamToUDP(upstream, stream net.Conn, activity *Activity) int64 {
	buffer := make([]byte, protocol.MaxDatagramBytes)
	var copied int64
	for {
		payload, err := protocol.ReadDatagram(stream, buffer)
		if err != nil {
			return copied
		}
		activity.Touch()
		if _, err := upstream.Write(payload); err != nil {
			return copied
		}
		copied += int64(len(payload))
	}
}

func relayUDPToStream(stream, upstream net.Conn, activity *Activity) int64 {
	buffer := make([]byte, protocol.MaxDatagramBytes)
	var copied int64
	for {
		count, err := upstream.Read(buffer)
		if err != nil {
			return copied
		}
		activity.Touch()
		if err := protocol.WriteDatagram(stream, buffer[:count]); err != nil {
			return copied
		}
		copied += int64(count)
	}
}
