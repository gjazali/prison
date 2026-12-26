package session

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"prison/internal/broker/control"
	"prison/internal/isolator"
	"prison/internal/isolator/isolatortest"
	"prison/internal/ui"
)

type recordingPublishBroker struct {
	control.BrokerControl
	publishedBox string
	request      control.PublishRequest
	calls        int
}

func (b *recordingPublishBroker) Publish(
	_ context.Context, box string, request control.PublishRequest,
) error {
	b.calls++
	b.publishedBox = box
	b.request = request
	return nil
}

func TestPublishPortsDispatchesByTransportKind(t *testing.T) {
	ports := []isolator.PortMapping{{Host: 40000, Guest: 3000}}

	t.Run("tcp transport publishes IPv4 address", func(t *testing.T) {
		fake := isolatortest.New()
		fake.Boxes["demo.prison"] = isolator.BoxInfo{
			Name:    "demo.prison",
			Exists:  true,
			Running: true,
			Transport: isolator.BoxTransport{
				Kind:    isolator.TransportTCP,
				Address: "192.168.100.10",
			},
		}
		broker := &recordingPublishBroker{}
		var errBuf bytes.Buffer
		s := &Session{
			Environment: &Environment{
				Isolator: fake,
				IO:       &ui.Console{Out: io.Discard, Err: &errBuf},
			},
			BoxName: "demo.prison",
		}
		s.publishPorts(context.Background(), broker, ports)
		if broker.calls != 1 || broker.publishedBox != "demo.prison" {
			t.Fatalf("Publish calls = %d, box = %q", broker.calls, broker.publishedBox)
		}
		if broker.request.Address != "192.168.100.10" || broker.request.VsockSocket != "" {
			t.Fatalf("PublishRequest = %+v", broker.request)
		}
		if len(broker.request.Ports) != 1 || broker.request.Ports[0].Host != 40000 ||
			broker.request.Ports[0].Guest != 3000 {
			t.Fatalf("Ports = %+v", broker.request.Ports)
		}
	})

	t.Run("vsock transport publishes socket path", func(t *testing.T) {
		fake := isolatortest.New()
		fake.Boxes["demo.prison"] = isolator.BoxInfo{
			Name:    "demo.prison",
			Exists:  true,
			Running: true,
			Transport: isolator.BoxTransport{
				Kind:    isolator.TransportVsock,
				Address: "/tmp/pz/box.sock",
			},
		}
		broker := &recordingPublishBroker{}
		var errBuf bytes.Buffer
		s := &Session{
			Environment: &Environment{
				Isolator: fake,
				IO:       &ui.Console{Out: io.Discard, Err: &errBuf},
			},
			BoxName: "demo.prison",
		}
		s.publishPorts(context.Background(), broker, ports)
		if broker.calls != 1 || broker.request.VsockSocket != "/tmp/pz/box.sock" ||
			broker.request.Address != "" {
			t.Fatalf("PublishRequest = %+v, calls = %d", broker.request, broker.calls)
		}
	})

	t.Run("missing transport warns without calling broker", func(t *testing.T) {
		fake := isolatortest.New()
		fake.Boxes["demo.prison"] = isolator.BoxInfo{
			Name:    "demo.prison",
			Exists:  true,
			Running: true,
		}
		broker := &recordingPublishBroker{}
		var errBuf bytes.Buffer
		s := &Session{
			Environment: &Environment{
				Isolator: fake,
				IO:       &ui.Console{Out: io.Discard, Err: &errBuf},
			},
			BoxName: "demo.prison",
		}
		s.publishPorts(context.Background(), broker, ports)
		if broker.calls != 0 || !strings.Contains(errBuf.String(), "no transport address") {
			t.Fatalf("calls = %d, stderr = %q", broker.calls, errBuf.String())
		}
	})

	t.Run("unsupported transport warns without calling broker", func(t *testing.T) {
		fake := isolatortest.New()
		fake.Boxes["demo.prison"] = isolator.BoxInfo{
			Name:    "demo.prison",
			Exists:  true,
			Running: true,
			Transport: isolator.BoxTransport{
				Kind:    isolator.TransportKind("pipe"),
				Address: "/tmp/pipe",
			},
		}
		broker := &recordingPublishBroker{}
		var errBuf bytes.Buffer
		s := &Session{
			Environment: &Environment{
				Isolator: fake,
				IO:       &ui.Console{Out: io.Discard, Err: &errBuf},
			},
			BoxName: "demo.prison",
		}
		s.publishPorts(context.Background(), broker, ports)
		if broker.calls != 0 || !strings.Contains(errBuf.String(), `transport "pipe" is not supported`) {
			t.Fatalf("calls = %d, stderr = %q", broker.calls, errBuf.String())
		}
	})

	t.Run("box lookup error warns without calling broker", func(t *testing.T) {
		fake := isolatortest.New()
		fake.Fail["Box"] = errors.New("state directory unavailable")
		broker := &recordingPublishBroker{}
		var errBuf bytes.Buffer
		s := &Session{
			Environment: &Environment{
				Isolator: fake,
				IO:       &ui.Console{Out: io.Discard, Err: &errBuf},
			},
			BoxName: "demo.prison",
		}
		s.publishPorts(context.Background(), broker, ports)
		if broker.calls != 0 || !strings.Contains(errBuf.String(), "state directory unavailable") {
			t.Fatalf("calls = %d, stderr = %q", broker.calls, errBuf.String())
		}
	})
}
