package session

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/state"
)

const portProbeTimeout = 100 * time.Millisecond

func (s *Session) resolveAndRecordPorts(
	record *state.ProjectRecord,
) ([]isolator.PortMapping, error) {
	ports, err := s.ResolvePorts()
	if err != nil {
		return nil, err
	}
	_, portsAreExplicit := s.resolveConfiguredPorts()
	if ports == nil && !portsAreExplicit && !s.IsHostlessMode() {
		s.Console().Warn("%s", PortsExhaustedMessage(
			s.Overrides.PortBase, s.Overrides.PortLimit))
	}
	// The record saves the block now so that another project cannot take it.
	if len(ports) > 0 && !portsAreExplicit && !s.IsHostlessMode() &&
		(record.PortBlock != ports[0].Host || record.PortBlockSize != len(ports)) {
		record.PortBlock = ports[0].Host
		record.PortBlockSize = len(ports)
		if err := s.Project.SaveRecord(record); err != nil {
			return nil, err
		}
	}
	return ports, nil
}

func normalizeExplicitPorts(raw []int) ([]int, error) {
	seen := make(map[int]bool, len(raw))
	ports := make([]int, 0, len(raw))
	for _, port := range raw {
		if err := config.ValidatePort("--port", port); err != nil {
			return nil, err
		}
		if seen[port] {
			continue
		}
		seen[port] = true
		ports = append(ports, port)
	}
	return ports, nil
}

func (s *Session) resolveConfiguredPorts() ([]int, bool) {
	if s.ExplicitPorts != nil {
		return append([]int(nil), *s.ExplicitPorts...), true
	}
	return config.ResolvePorts(s.Overrides, s.Config)
}

func (s *Session) ResolvePorts() ([]isolator.PortMapping, error) {
	guestPorts, explicit := s.resolveConfiguredPorts()
	if explicit {
		mappings := make([]isolator.PortMapping, 0, len(guestPorts))
		for _, port := range guestPorts {
			mappings = append(mappings,
				isolator.PortMapping{Host: port, Guest: port})
		}
		return mappings, nil
	}
	if s.IsHostlessMode() {
		if s.Record != nil && s.Record.Box != nil &&
			s.Record.Box.Workspace == state.WorkspaceModeHostless &&
			len(s.Record.Box.Ports) > 0 {
			mappings := make([]isolator.PortMapping, 0, len(s.Record.Box.Ports))
			for _, pair := range s.Record.Box.Ports {
				mappings = append(mappings, isolator.PortMapping{
					Host:  pair[0],
					Guest: pair[1],
				})
			}
			return mappings, nil
		}
		return nil, nil
	}
	if len(guestPorts) == 0 {
		return nil, nil
	}
	base, err := s.allocatePortBlock(len(guestPorts))
	if err != nil {
		return nil, err
	}
	if base == 0 {
		return nil, nil
	}
	mappings := make([]isolator.PortMapping, 0, len(guestPorts))
	for index, guest := range guestPorts {
		mappings = append(mappings, isolator.PortMapping{
			Host:  base + index,
			Guest: guest,
		})
	}
	return mappings, nil
}

func (s *Session) allocatePortBlock(size int) (int, error) {
	claimed, err := s.Root.ClaimedPortBlocks()
	if err != nil {
		return 0, err
	}
	taken := map[int]bool{}
	for id, claim := range claimed {
		if id == s.Project.ID {
			continue
		}
		claimSize := claim.Size
		if claimSize <= 0 {
			claimSize = len(config.DefaultPorts)
		}
		for offset := 0; offset < claimSize; offset++ {
			taken[claim.Base+offset] = true
		}
	}
	if s.Record != nil && s.Record.PortBlock != 0 {
		base := s.Record.PortBlock
		recordedSize := s.Record.ClaimedPortBlockSize()
		if recordedSize <= 0 {
			recordedSize = len(config.DefaultPorts)
		}
		// This project's box publishes `[base, base+recordedSize)`. Added tail
		// ports require a loopback probe.
		tailFree := size <= recordedSize ||
			s.isPortBlockFree(base+recordedSize, size-recordedSize)
		if base >= s.Overrides.PortBase &&
			base+size-1 <= s.Overrides.PortLimit &&
			!blockIsTaken(taken, base, size) &&
			tailFree {
			return base, nil
		}
	}
	for base := s.Overrides.PortBase; base+size-1 <= s.Overrides.PortLimit; base += size {
		if blockIsTaken(taken, base, size) {
			continue
		}
		if !s.isPortBlockFree(base, size) {
			continue
		}
		return base, nil
	}
	return 0, nil
}

func (s *Session) isPortBlockFree(base, size int) bool {
	if s.portBlockFree != nil {
		return s.portBlockFree(base, size)
	}
	return blockIsFree(base, size)
}

func blockIsTaken(taken map[int]bool, base, size int) bool {
	for offset := 0; offset < size; offset++ {
		if taken[base+offset] {
			return true
		}
	}
	return false
}

func blockIsFree(base, size int) bool {
	for offset := 0; offset < size; offset++ {
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(base+offset))
		connection, err := net.DialTimeout("tcp", address, portProbeTimeout)
		if err == nil {
			connection.Close()
			return false
		}
	}
	return true
}

func PortsExhaustedMessage(base, limit int) string {
	return fmt.Sprintf(
		"host ports %d to %d are all taken. Remove an unused box with "+
			"`prison rm` or set the ports in prison.toml", base, limit)
}

// publishPorts has the broker forward host loopback ports into the box (over
// vsock on macOS or over TCP on Linux).
func (s *Session) publishPorts(
	ctx context.Context, client control.BrokerControl,
	ports []isolator.PortMapping,
) {
	if len(ports) == 0 || client == nil {
		return
	}
	box, err := s.Isolator.Box(ctx, s.BoxName)
	if err != nil {
		s.Console().Warn("cannot publish the ports: %v", err)
		return
	}
	if !box.Transport.Ready() {
		s.Console().Warn(
			"cannot publish the ports because the box has no transport address")
		return
	}
	var request control.PublishRequest
	switch box.Transport.Kind {
	case isolator.TransportTCP:
		request.Address = box.Transport.Address
	case isolator.TransportVsock:
		request.VsockSocket = box.Transport.Address
	default:
		s.Console().Warn(
			"cannot publish the ports because transport %q is not supported",
			box.Transport.Kind)
		return
	}
	for _, port := range ports {
		request.Ports = append(request.Ports,
			control.PortForward{Host: port.Host, Guest: port.Guest})
	}
	if err := client.Publish(ctx, s.BoxName, request); err != nil {
		s.Console().Warn("cannot publish the ports: %v", err)
	}
}

// UnpublishPorts does not start the broker because a stopped broker has no
// forwards.
func (e *Environment) UnpublishPorts(ctx context.Context, boxName string) {
	client := e.BrokerControl()
	if client == nil {
		return
	}
	rpcCtx, cancel := context.WithTimeout(ctx, brokerReloadTimeout)
	defer cancel()
	if client.Alive(rpcCtx) {
		_ = client.Unpublish(rpcCtx, boxName)
	}
}
