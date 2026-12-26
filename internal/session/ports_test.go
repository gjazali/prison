package session

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"prison/internal/isolator"
	"prison/internal/isolator/isolatortest"
	"prison/internal/ui"
)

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
		broker := &fakeBroker{}
		var errBuf bytes.Buffer
		s := &Session{
			Environment: &Environment{
				Isolator: fake,
				IO:       &ui.Console{Out: io.Discard, Err: &errBuf},
			},
			BoxName: "demo.prison",
		}
		s.publishPorts(context.Background(), broker, ports)
		if len(broker.publishRequests) != 1 || broker.publishedBoxes[0] != "demo.prison" {
			t.Fatalf("Publish calls = %d, boxes = %v",
				len(broker.publishRequests), broker.publishedBoxes)
		}
		request := broker.publishRequests[0]
		if request.Address != "192.168.100.10" || request.VsockSocket != "" {
			t.Fatalf("PublishRequest = %+v", request)
		}
		if len(request.Ports) != 1 || request.Ports[0].Host != 40000 ||
			request.Ports[0].Guest != 3000 {
			t.Fatalf("Ports = %+v", request.Ports)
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
		broker := &fakeBroker{}
		var errBuf bytes.Buffer
		s := &Session{
			Environment: &Environment{
				Isolator: fake,
				IO:       &ui.Console{Out: io.Discard, Err: &errBuf},
			},
			BoxName: "demo.prison",
		}
		s.publishPorts(context.Background(), broker, ports)
		if len(broker.publishRequests) != 1 ||
			broker.publishRequests[0].VsockSocket != "/tmp/pz/box.sock" ||
			broker.publishRequests[0].Address != "" {
			t.Fatalf("PublishRequests = %+v", broker.publishRequests)
		}
	})

	t.Run("missing transport warns without calling broker", func(t *testing.T) {
		fake := isolatortest.New()
		fake.Boxes["demo.prison"] = isolator.BoxInfo{
			Name:    "demo.prison",
			Exists:  true,
			Running: true,
		}
		broker := &fakeBroker{}
		var errBuf bytes.Buffer
		s := &Session{
			Environment: &Environment{
				Isolator: fake,
				IO:       &ui.Console{Out: io.Discard, Err: &errBuf},
			},
			BoxName: "demo.prison",
		}
		s.publishPorts(context.Background(), broker, ports)
		if len(broker.publishRequests) != 0 || !strings.Contains(errBuf.String(), "no transport address") {
			t.Fatalf("calls = %d, stderr = %q", len(broker.publishRequests), errBuf.String())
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
		broker := &fakeBroker{}
		var errBuf bytes.Buffer
		s := &Session{
			Environment: &Environment{
				Isolator: fake,
				IO:       &ui.Console{Out: io.Discard, Err: &errBuf},
			},
			BoxName: "demo.prison",
		}
		s.publishPorts(context.Background(), broker, ports)
		if len(broker.publishRequests) != 0 ||
			!strings.Contains(errBuf.String(), `transport "pipe" is not supported`) {
			t.Fatalf("calls = %d, stderr = %q", len(broker.publishRequests), errBuf.String())
		}
	})

	t.Run("box lookup error warns without calling broker", func(t *testing.T) {
		fake := isolatortest.New()
		fake.Fail["Box"] = errors.New("state directory unavailable")
		broker := &fakeBroker{}
		var errBuf bytes.Buffer
		s := &Session{
			Environment: &Environment{
				Isolator: fake,
				IO:       &ui.Console{Out: io.Discard, Err: &errBuf},
			},
			BoxName: "demo.prison",
		}
		s.publishPorts(context.Background(), broker, ports)
		if len(broker.publishRequests) != 0 ||
			!strings.Contains(errBuf.String(), "state directory unavailable") {
			t.Fatalf("calls = %d, stderr = %q", len(broker.publishRequests), errBuf.String())
		}
	})

	t.Run("nil broker client is ignored safely", func(t *testing.T) {
		fake := isolatortest.New()
		var errBuf bytes.Buffer
		s := &Session{
			Environment: &Environment{
				Isolator: fake,
				IO:       &ui.Console{Out: io.Discard, Err: &errBuf},
			},
			BoxName: "demo.prison",
		}
		s.publishPorts(context.Background(), nil, ports)
		if errBuf.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", errBuf.String())
		}
	})
}

func TestUnpublishPortsHandlesNilRootAndInjectedBroker(t *testing.T) {
	var nilEnv *Environment
	nilEnv.UnpublishPorts(context.Background(), "demo.prison")

	emptyEnv := &Environment{}
	emptyEnv.UnpublishPorts(context.Background(), "demo.prison")

	broker := &fakeBroker{}
	env := &Environment{BrokerClient: broker}
	env.UnpublishPorts(context.Background(), "demo.prison")
	if !slices.Equal(broker.unpublishedBoxes, []string{"demo.prison"}) {
		t.Fatalf("unpublishedBoxes = %v, want [demo.prison]",
			broker.unpublishedBoxes)
	}
}
