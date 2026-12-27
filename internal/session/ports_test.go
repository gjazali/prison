package session

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/isolator/isolatortest"
	"prison/internal/state"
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

func TestAllocatePortBlockRespectsEachProjectsBlockSize(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	firstDir := t.TempDir()
	secondDir := t.TempDir()
	thirdDir := t.TempDir()
	first, err := root.Project(firstDir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := root.Project(secondDir)
	if err != nil {
		t.Fatal(err)
	}
	third, err := root.Project(thirdDir)
	if err != nil {
		t.Fatal(err)
	}

	// Project `first` claims ports 40000 through 40005 via `PortBlockSize`.
	if err := first.SaveRecord(&state.ProjectRecord{
		Path:          firstDir,
		PortBlock:     40000,
		PortBlockSize: 6,
	}); err != nil {
		t.Fatal(err)
	}
	// Project `second` is an older record with contiguous `Box.Ports` at
	// 40006 through 40008.
	if err := second.SaveRecord(&state.ProjectRecord{
		Path:      secondDir,
		PortBlock: 40006,
		Box: &state.BoxShape{
			Ports: [][2]int{{40006, 3000}, {40007, 5173}, {40008, 8000}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Project `fourth` is an older record without `PortBlockSize` or
	// `Box.Ports`. It claims `len(config.DefaultPorts)` ports at 40012.
	fourthDir := t.TempDir()
	fourth, err := root.Project(fourthDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fourth.SaveRecord(&state.ProjectRecord{
		Path:      fourthDir,
		PortBlock: 40012,
	}); err != nil {
		t.Fatal(err)
	}

	// Ports 40000 through 40008 are taken, so the first aligned 2-port block
	// is 40010.
	thirdRecord := &state.ProjectRecord{Path: thirdDir}
	s := &Session{
		Environment: &Environment{
			Root: root,
			Overrides: &config.Overrides{
				PortBase:  40000,
				PortLimit: 40030,
			},
		},
		Project:       third,
		Record:        thirdRecord,
		portBlockFree: func(int, int) bool { return true },
	}
	base, err := s.allocatePortBlock(2)
	if err != nil {
		t.Fatalf("allocatePortBlock(2): %v", err)
	}
	if base != 40010 {
		t.Fatalf("allocatePortBlock(2) = %d, want 40010", base)
	}

	// Default ports skip 40000 through 40015 and save `PortBlockSize`.
	ports, err := s.resolveAndRecordPorts(thirdRecord)
	if err != nil {
		t.Fatalf("resolveAndRecordPorts: %v", err)
	}
	wantCount := len(config.DefaultPorts)
	wantBase := 40012 + wantCount
	if len(ports) != wantCount || ports[0].Host != wantBase {
		t.Fatalf("ports = %+v, want %d ports starting at %d",
			ports, wantCount, wantBase)
	}
	saved, err := third.Record()
	if err != nil || saved == nil {
		t.Fatalf("Record = %v, %v", saved, err)
	}
	if saved.PortBlock != wantBase || saved.PortBlockSize != wantCount {
		t.Fatalf("saved PortBlock=%d PortBlockSize=%d, want %d, %d",
			saved.PortBlock, saved.PortBlockSize, wantBase, wantCount)
	}
}

func TestAllocatePortBlockProbesAddedTailPortsOnGrowth(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	project, err := root.Project(dir)
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{
		Path:          dir,
		PortBlock:     40000,
		PortBlockSize: 4,
	}
	if err := project.SaveRecord(record); err != nil {
		t.Fatal(err)
	}

	// Ports 40000 through 40003 belong to this box, and port 40005 is busy on
	// the host.
	busy := map[int]bool{
		40000: true, 40001: true, 40002: true, 40003: true,
		40005: true,
	}
	probe := func(base, size int) bool {
		for offset := range size {
			if busy[base+offset] {
				return false
			}
		}
		return true
	}
	s := &Session{
		Environment: &Environment{
			Root: root,
			Overrides: &config.Overrides{
				PortBase:  40000,
				PortLimit: 40030,
			},
		},
		Project:       project,
		Record:        record,
		portBlockFree: probe,
	}

	// Same size reuses 40000 without probing ports 40000 through 40003.
	sameBase, err := s.allocatePortBlock(4)
	if err != nil {
		t.Fatalf("allocatePortBlock(4): %v", err)
	}
	if sameBase != 40000 {
		t.Fatalf("allocatePortBlock(4) = %d, want 40000", sameBase)
	}

	// Growing to 6 ports probes 40004 and 40005, detects 40005 is busy, and
	// moves to 40006.
	grownBase, err := s.allocatePortBlock(6)
	if err != nil {
		t.Fatalf("allocatePortBlock(6): %v", err)
	}
	if grownBase != 40006 {
		t.Fatalf("allocatePortBlock(6) = %d, want 40006", grownBase)
	}
}
