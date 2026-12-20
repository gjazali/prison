package config

import (
	"os/exec"
	"slices"
	"strings"
)

const fallbackPager = "less -R"

// ResolveInmates takes a nil project when the project is untrusted.
func ResolveInmates(
	overrides *Overrides, project *Project, global *Global) []string {
	if overrides != nil && overrides.Inmates != nil {
		return slices.Clone(*overrides.Inmates)
	}
	if project != nil && project.Prison.Inmates != nil {
		return slices.Clone(*project.Prison.Inmates)
	}
	if global != nil && global.Prison.Inmates != nil {
		return slices.Clone(*global.Prison.Inmates)
	}
	return []string{}
}

func ResolveCPUs(overrides *Overrides, project *Project) int {
	if overrides != nil && overrides.CPUs != nil {
		return *overrides.CPUs
	}
	if project != nil && project.Box.CPUs != nil {
		return *project.Box.CPUs
	}
	return DefaultCPUs
}

func ResolveMemory(overrides *Overrides, project *Project) string {
	if overrides != nil && overrides.Memory != nil {
		return *overrides.Memory
	}
	if project != nil && project.Box.Memory != nil {
		return *project.Box.Memory
	}
	return DefaultMemory
}

func ResolveWorkspaceMode(overrides *Overrides, project *Project) (string, bool) {
	if overrides != nil && overrides.Workspace != nil {
		return *overrides.Workspace, true
	}
	if project != nil && project.Box.Workspace != nil {
		return *project.Box.Workspace, true
	}
	return DefaultWorkspaceMode, false
}

func ResolveWorkspaceDisk(overrides *Overrides, project *Project) (string, bool) {
	if overrides != nil && overrides.Disk != nil {
		return *overrides.Disk, true
	}
	if project != nil && project.Box.Disk != nil {
		return *project.Box.Disk, true
	}
	return DefaultWorkspaceDisk, false
}

func ResolveSudo(overrides *Overrides, project *Project) bool {
	if overrides != nil && overrides.Sudo != nil {
		return *overrides.Sudo
	}
	if project != nil && project.Box.Sudo != nil {
		return *project.Box.Sudo
	}
	return false
}

func ResolvePorts(overrides *Overrides, project *Project) ([]int, bool) {
	if overrides != nil && overrides.Ports != nil {
		return slices.Clone(*overrides.Ports), true
	}
	if project != nil && project.Box.Ports != nil {
		return slices.Clone(*project.Box.Ports), true
	}
	return slices.Clone(DefaultPorts), false
}

// ResolvePager returns an empty string to turn paging off.
func ResolvePager(
	overrides *Overrides, global *Global,
	getenv func(string) (string, bool)) string {
	if overrides != nil && overrides.Pager != nil {
		return *overrides.Pager
	}
	if global != nil && global.Checkpoint.Pager != nil {
		return *global.Checkpoint.Pager
	}
	if getenv != nil {
		if pager, set := getenv("PAGER"); set {
			return strings.TrimSpace(pager)
		}
	}
	if _, err := exec.LookPath("less"); err == nil {
		return fallbackPager
	}
	return ""
}

// ResolveDiffTool returns an empty string when prison renders the diff
// itself.
func ResolveDiffTool(overrides *Overrides, global *Global) string {
	if overrides != nil && overrides.DiffTool != nil {
		return *overrides.DiffTool
	}
	if global != nil && global.Checkpoint.DiffTool != nil {
		return *global.Checkpoint.DiffTool
	}
	return ""
}

func ResolveCheckpointAuto(project *Project, global *Global) bool {
	if project != nil && project.Checkpoint.Auto != nil {
		return *project.Checkpoint.Auto
	}
	if global != nil && global.Checkpoint.Auto != nil {
		return *global.Checkpoint.Auto
	}
	return true
}

func ResolveCheckpointMaxAuto(project *Project, global *Global) int {
	if project != nil && project.Checkpoint.MaxAuto != nil {
		return *project.Checkpoint.MaxAuto
	}
	if global != nil && global.Checkpoint.MaxAuto != nil {
		return *global.Checkpoint.MaxAuto
	}
	return DefaultMaxAutoCheckpoints
}

func ResolveCheckpointGitignore(project *Project, global *Global) bool {
	if project != nil && project.Checkpoint.Gitignore != nil {
		return *project.Checkpoint.Gitignore
	}
	if global != nil && global.Checkpoint.Gitignore != nil {
		return *global.Checkpoint.Gitignore
	}
	return true
}

// ResolveInmatePlugins unions global and project `[inmates.<name>]`
// marketplaces and plugins for `inmateName` (and any of its `aliases`),
// preserving order with global entries first and removing duplicates.
func ResolveInmatePlugins(
	project *Project, global *Global, inmateName string, aliases []string,
) InmateConfig {
	keys := make([]string, 0, 1+len(aliases))
	keys = append(keys, inmateName)
	keys = append(keys, aliases...)

	var resolved InmateConfig
	seenMarketplaces := map[string]bool{}
	seenPlugins := map[string]bool{}
	appendFrom := func(table map[string]InmateConfig) {
		if len(table) == 0 {
			return
		}
		for _, key := range keys {
			entry, ok := table[key]
			if !ok {
				continue
			}
			for _, m := range entry.Marketplaces {
				if !seenMarketplaces[m] {
					seenMarketplaces[m] = true
					resolved.Marketplaces = append(resolved.Marketplaces, m)
				}
			}
			for _, p := range entry.Plugins {
				if !seenPlugins[p] {
					seenPlugins[p] = true
					resolved.Plugins = append(resolved.Plugins, p)
				}
			}
		}
	}
	if global != nil {
		appendFrom(global.Inmates)
	}
	if project != nil {
		appendFrom(project.Inmates)
	}
	return resolved
}

// ResolveMCPServers merges global and project `[[mcp.servers]]` by server
// name. A project entry with the same name replaces the global entry, and an
// entry with `enabled = false` disables it for the project.
func ResolveMCPServers(project *Project, global *Global) []MCPServer {
	var ordered []MCPServer
	indexByName := map[string]int{}

	if global != nil {
		for _, server := range global.MCP.Servers {
			if !server.IsEnabled() {
				continue
			}
			indexByName[server.Name] = len(ordered)
			ordered = append(ordered, server)
		}
	}
	if project != nil {
		for _, server := range project.MCP.Servers {
			if existingIdx, exists := indexByName[server.Name]; exists {
				if !server.IsEnabled() {
					ordered[existingIdx] = MCPServer{}
					delete(indexByName, server.Name)
					continue
				}
				ordered[existingIdx] = server
				continue
			}
			if !server.IsEnabled() {
				continue
			}
			indexByName[server.Name] = len(ordered)
			ordered = append(ordered, server)
		}
	}

	resolved := make([]MCPServer, 0, len(ordered))
	for _, server := range ordered {
		if server.Name != "" {
			resolved = append(resolved, server)
		}
	}
	return resolved
}
