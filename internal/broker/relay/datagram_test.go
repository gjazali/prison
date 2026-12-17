package relay

import (
	"bytes"
	"net"
	"testing"
	"time"

	"prison/internal/broker/protocol"
)

func TestSpliceDatagramsBidirectionalAndIdleExpiry(t *testing.T) {
	clientStream, brokerStream := net.Pipe()
	brokerUpstream, remoteUpstream := net.Pipe()
	defer clientStream.Close()
	defer remoteUpstream.Close()

	movedCh := make(chan int64, 1)
	go func() {
		movedCh <- SpliceDatagrams(brokerStream, brokerUpstream, 180*time.Millisecond)
	}()

	// Echo datagrams on the upstream side so traffic keeps the session alive
	// beyond one idle interval without mid-frame deadline corruption.
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := remoteUpstream.Read(buf)
			if err != nil {
				return
			}
			if _, err := remoteUpstream.Write(append([]byte("ok:"), buf[:n]...)); err != nil {
				return
			}
		}
	}()

	scratch := make([]byte, 1024)
	for round := 0; round < 3; round++ {
		time.Sleep(100 * time.Millisecond)
		if err := protocol.WriteDatagram(clientStream, []byte("ping")); err != nil {
			t.Fatalf("round %d WriteDatagram: %v", round, err)
		}
		reply, err := protocol.ReadDatagram(clientStream, scratch)
		if err != nil {
			t.Fatalf("round %d ReadDatagram: %v", round, err)
		}
		if !bytes.Equal(reply, []byte("ok:ping")) {
			t.Fatalf("round %d reply = %q, want ok:ping", round, reply)
		}
	}

	// Stop sending and verify the idle watchdog closes the relay promptly.
	select {
	case moved := <-movedCh:
		want := int64(3 * (len("ping") + len("ok:ping")))
		if moved != want {
			t.Fatalf("moved = %d, want %d", moved, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SpliceDatagrams did not stop after idle timeout")
	}
}
