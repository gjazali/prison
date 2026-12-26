package session

import (
	"fmt"
	"strconv"
	"strings"

	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/state"
)

func (s *Session) Shape(image string, ports []isolator.PortMapping,
	shadowPaths []string) *state.BoxShape {
	recorded := make([][2]int, 0, len(ports))
	for _, mapping := range ports {
		recorded = append(recorded, [2]int{mapping.Host, mapping.Guest})
	}
	shape := &state.BoxShape{
		Image:   image,
		CPUs:    config.ResolveCPUs(s.Overrides, s.Config),
		Memory:  config.ResolveMemory(s.Overrides, s.Config),
		Sudo:    config.ResolveSudo(s.Overrides, s.Config),
		Network: s.Overrides.Network,
		Shadow:  shadowPaths,
		Ports:   recorded,
		Inmates: append([]string(nil), s.InmateNames...),
	}
	if s.IsHostlessMode() {
		shape.Workspace = state.WorkspaceModeHostless
		shape.Disk = s.WorkspaceDiskSize()
	}
	return shape
}

func DescribeShapeDrift(recorded, resolved *state.BoxShape) []string {
	if recorded == nil || resolved == nil {
		return nil
	}
	var drift []string
	compare := func(field, was, now string) {
		if was != now {
			drift = append(drift, fmt.Sprintf(
				"%s changed from %s to %s", field, was, now))
		}
	}
	compare("the image", recorded.Image, resolved.Image)
	compare("cpus", strconv.Itoa(recorded.CPUs), strconv.Itoa(resolved.CPUs))
	compare("memory", recorded.Memory, resolved.Memory)
	compare("sudo", yesNo(recorded.Sudo), yesNo(resolved.Sudo))
	compare("the network", recorded.Network, resolved.Network)
	recordedWorkspace := workspaceModeOrDefault(recorded.Workspace)
	resolvedWorkspace := workspaceModeOrDefault(resolved.Workspace)
	compare("the workspace mode", recordedWorkspace, resolvedWorkspace)
	if recordedWorkspace == state.WorkspaceModeHostless &&
		resolvedWorkspace == state.WorkspaceModeHostless {
		compare("the workspace disk",
			workspaceDiskOrDefault(recorded.Disk),
			workspaceDiskOrDefault(resolved.Disk))
	}
	compare("the shadowed directories",
		joinOrNone(recorded.Shadow), joinOrNone(resolved.Shadow))
	compare("the inmates",
		joinOrNone(recorded.Inmates), joinOrNone(resolved.Inmates))
	compare("the published ports",
		joinPorts(recorded.Ports), joinPorts(resolved.Ports))
	return drift
}

func workspaceModeOrDefault(mode string) string {
	if mode == "" {
		return state.WorkspaceModeMount
	}
	return mode
}

func workspaceDiskOrDefault(size string) string {
	if size == "" {
		return config.DefaultWorkspaceDisk
	}
	return size
}

func joinOrNone(values []string) string {
	if len(values) == 0 {
		return "none"
	}
	return strings.Join(values, ", ")
}

func joinPorts(ports [][2]int) string {
	if len(ports) == 0 {
		return "none"
	}
	rendered := make([]string, 0, len(ports))
	for _, mapping := range ports {
		rendered = append(rendered,
			strconv.Itoa(mapping[0])+":"+strconv.Itoa(mapping[1]))
	}
	return strings.Join(rendered, " ")
}
