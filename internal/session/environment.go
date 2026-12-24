package session

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"prison/internal/broker/control"
	"prison/internal/broker/protocol"
	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/plugin"
	"prison/internal/policy"
	"prison/internal/state"
	"prison/internal/vault"
)

const GuestHome = "/home/dev"

const MiseGuestDir = GuestHome + "/.local/share/mise"

const WorkspaceDir = "/workspace"

const TrustStorePath = "/etc/ssl/certs/ca-certificates.crt"

var TrustStoreVariables = []string{
	"SSL_CERT_FILE",
	"NODE_EXTRA_CA_CERTS",
	"REQUESTS_CA_BUNDLE",
	"CURL_CA_BUNDLE",
	"GIT_SSL_CAINFO",
}

// PlaceholderToken returns the fake API key that inmates see. The broker
// replaces it with the real credential.
func (s *Session) PlaceholderToken() string {
	return "prison-placeholder-" + s.Project.ID
}

func (s *Session) PlaceholderTail() string {
	placeholder := s.PlaceholderToken()
	if len(placeholder) <= 20 {
		return placeholder
	}
	return placeholder[len(placeholder)-20:]
}

func (s *Session) IsHostlessProject() bool {
	return s != nil && s.Record != nil && s.Record.IsHostlessProject()
}

func (s *Session) WorkspaceMode() string {
	if s == nil {
		return state.WorkspaceModeMount
	}
	if s.IsHostlessProject() {
		return state.WorkspaceModeHostless
	}
	if s.ExplicitWorkspace != "" {
		return s.ExplicitWorkspace
	}
	if mode, explicit := config.ResolveWorkspaceMode(s.Overrides, s.Config); explicit {
		return mode
	}
	if s.Record != nil && s.Record.WorkspaceMode != "" {
		return s.Record.WorkspaceMode
	}
	return state.WorkspaceModeMount
}

func (s *Session) IsHostlessMode() bool {
	return s.WorkspaceMode() == state.WorkspaceModeHostless
}

func (s *Session) WorkspaceDiskSize() string {
	if s == nil {
		return config.DefaultWorkspaceDisk
	}
	if s.ExplicitDisk != "" {
		return s.ExplicitDisk
	}
	if size, explicit := config.ResolveWorkspaceDisk(s.Overrides, s.Config); explicit {
		return size
	}
	if s.Record != nil && s.Record.Box != nil && s.Record.Box.Disk != "" {
		return s.Record.Box.Disk
	}
	return config.DefaultWorkspaceDisk
}

func (s *Session) CreationEnvironment(token string, sudo bool,
	persistPaths []string) []string {
	assignments := []string{
		"PRISON_TOKEN=" + token,
		"PRISON_BROKER_PORT=" + strconv.Itoa(s.Overrides.BrokerPort),
		"PRISON_SUDO=" + yesNo(sudo),
		"LANG=C.UTF-8",
	}
	if len(persistPaths) > 0 {
		assignments = append(assignments,
			"PRISON_PERSIST_PATHS="+strings.Join(persistPaths, ":"))
	}
	if !s.IsHostlessMode() && s.Directory != "" &&
		directoryExists(filepath.Join(s.Directory, ".git")) {
		// Host git will run commands from `.git/config`, such as
		// `core.fsmonitor`.
		assignments = append(assignments,
			"PRISON_READ_ONLY_FILES="+WorkspaceDir+"/.git/config")
	}
	return assignments
}

// ExecEnvironment returns the environment for commands in the box. A later
// source replaces an earlier one for the same name.
func (s *Session) ExecEnvironment(ctx context.Context, client *control.Client,
	term string) ([]string, error) {
	collected := newAssignments()
	collected.set("LANG", "C.UTF-8")
	for _, inmate := range s.Inmates {
		for _, assignment := range inmate.EnvironmentAssignments() {
			collected.add(assignment)
		}
	}
	for _, inmate := range s.Inmates {
		assignments, err := plugin.HostEnvironment(inmate, s.HomeDir)
		if err != nil {
			return nil, fmt.Errorf(
				"cannot read the %s inmate's [host] environment: %w",
				inmate.Name, err)
		}
		for _, assignment := range assignments {
			collected.add(assignment)
		}
	}
	authProfiles := s.inmateAuthProfiles()
	activeCredentials := s.ActiveInmateCredentials(ctx, client)
	for _, inmate := range s.Inmates {
		if inmate.Auth == nil || authProfiles[inmate.Name] == vault.InBoxInmateProfile {
			continue
		}
		baseURLVariable := inmate.Auth.BaseURLVariable
		tokenVariable := inmate.Auth.TokenVariable
		if active := activeCredentials[inmate.Name]; active != nil {
			if active.BaseURLVariable != "" {
				baseURLVariable = active.BaseURLVariable
			}
			if active.TokenVariable != "" {
				tokenVariable = active.TokenVariable
			}
			for _, assignment := range active.EnvironmentAssignments() {
				collected.add(assignment)
			}
		}
		if baseURLVariable != "" {
			collected.set(baseURLVariable,
				"http://"+protocol.InmateHost(inmate.Name))
		}
		if tokenVariable != "" {
			collected.set(tokenVariable, s.PlaceholderToken())
		}
	}
	if client != nil {
		variables, err := client.ProjectEnvironment(ctx, s.Project.ID)
		if err != nil {
			return nil, fmt.Errorf(
				"cannot read this project's secrets from the broker: %w", err)
		}
		for _, assignment := range variables {
			collected.add(assignment)
		}
	}
	for _, name := range TrustStoreVariables {
		collected.set(name, TrustStorePath)
	}
	if s.Config != nil {
		for name, value := range s.Config.Environment {
			collected.set(name, value)
		}
	}
	if term != "" {
		collected.set("TERM", term)
		if colour := os.Getenv("COLORTERM"); colour != "" {
			collected.set("COLORTERM", colour)
		}
	}
	return collected.sorted(), nil
}

type assignments struct {
	values map[string]string
	order  []string
}

func newAssignments() *assignments {
	return &assignments{values: map[string]string{}}
}

func (a *assignments) set(name, value string) {
	if name == "" {
		return
	}
	if _, seen := a.values[name]; !seen {
		a.order = append(a.order, name)
	}
	a.values[name] = value
}

func (a *assignments) add(assignment string) {
	name, value, found := strings.Cut(assignment, "=")
	if !found {
		return
	}
	a.set(name, value)
}

func (a *assignments) sorted() []string {
	names := append([]string(nil), a.order...)
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, name+"="+a.values[name])
	}
	return out
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func (s *Session) ConfiguredShadowPaths() []string {
	if s.Config == nil || len(s.Config.Box.Shadow) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var paths []string
	for _, candidate := range s.Config.Box.Shadow {
		candidate = strings.Trim(candidate, "/")
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		paths = append(paths, candidate)
	}
	sort.Strings(paths)
	return paths
}

func (s *Session) ShadowPaths() []string {
	if s.IsHostlessMode() {
		return nil
	}
	return s.ConfiguredShadowPaths()
}

func (s *Session) PersistPaths() []string {
	seen := map[string]bool{MiseGuestDir: true}
	paths := []string{MiseGuestDir}
	for _, inmate := range s.Inmates {
		for _, guestPath := range inmate.Persist.Paths {
			if !seen[guestPath] {
				seen[guestPath] = true
				paths = append(paths, guestPath)
			}
		}
	}
	return paths
}

// PersistedHome returns the host directory behind the inmate home in the
// box. The first persist path is that home.
func (s *Session) PersistedHome(inmate *plugin.Inmate) string {
	if len(inmate.Persist.Paths) == 0 {
		return s.Project.HomeDir(inmate.Name)
	}
	return s.hostPathForGuestPath(inmate, inmate.Persist.Paths[0])
}

func (s *Session) hostPathForGuestPath(inmate *plugin.Inmate,
	guestPath string) string {
	relative := strings.TrimPrefix(guestPath, GuestHome+"/")
	relative = strings.TrimPrefix(relative, "/")
	return filepath.Join(s.Project.HomeDir(inmate.Name),
		filepath.FromSlash(relative))
}

func (s *Session) Disks() []isolator.DiskMount {
	if !s.IsHostlessMode() || s.Project == nil {
		return nil
	}
	return []isolator.DiskMount{{
		Source: s.Project.WorkspaceDisk(),
		Target: WorkspaceDir,
	}}
}

func (s *Session) Mounts(shadowPaths []string) []isolator.Mount {
	var mounts []isolator.Mount
	if !s.IsHostlessMode() {
		mounts = append(mounts, isolator.Mount{
			Source: s.Directory,
			Target: WorkspaceDir,
		})
		for _, relative := range shadowPaths {
			mounts = append(mounts, isolator.Mount{
				Source: s.Project.ShadowDir(relative),
				Target: path.Join(WorkspaceDir, filepath.ToSlash(relative)),
			})
		}
		if s.Directory != "" &&
			directoryExists(filepath.Join(s.Directory, ".git")) {
			mounts = append(mounts, isolator.Mount{
				Source:   s.Project.EmptyDir(),
				Target:   WorkspaceDir + "/.git/hooks",
				ReadOnly: true,
			})
		}
	}
	mounts = append(mounts, isolator.Mount{
		Source: s.Project.MiseDir(),
		Target: MiseGuestDir,
	})
	for _, inmate := range s.Inmates {
		for _, guestPath := range inmate.Persist.Paths {
			mounts = append(mounts, isolator.Mount{
				Source: s.hostPathForGuestPath(inmate, guestPath),
				Target: guestPath,
			})
		}
	}
	return mounts
}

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

// EgressEntry records a canonical egress host pattern and the configuration
// source that contributes it to a session.
type EgressEntry struct {
	Pattern string
	Source  string
}

// EgressEntries resolves the source-tagged egress host patterns contributed by
// enabled inmates, project configuration, and active remote MCP servers.
func (s *Session) EgressEntries() []EgressEntry {
	authProfiles := s.inmateAuthProfiles()
	var entries []EgressEntry
	add := func(raw, source string) {
		if raw == "" {
			return
		}
		pattern := raw
		if parsed, err := policy.ParsePattern(raw); err == nil {
			pattern = parsed.String()
		}
		entries = append(entries, EgressEntry{Pattern: pattern, Source: source})
	}
	for _, inmate := range s.Inmates {
		for _, host := range inmate.Egress.Hosts {
			add(host, "inmate")
		}
		if inmate.Auth != nil && inmate.Auth.InBox != nil &&
			authProfiles[inmate.Name] == vault.InBoxInmateProfile {
			for _, host := range inmate.Auth.InBox.Hosts {
				add(host, "inmate")
			}
		}
	}
	if s.Config != nil {
		for _, host := range s.Config.Egress.Hosts {
			add(host, ProjectConfigFileName)
		}
	}
	for _, server := range s.ActiveMCPServers() {
		if host := server.EgressHostPattern(); host != "" {
			add(host, "mcp")
		}
	}
	return entries
}

func (s *Session) Profile() *control.Profile {
	profile := &control.Profile{Written: time.Now()}
	authProfiles := s.inmateAuthProfiles()
	for _, inmate := range s.Inmates {
		if inmate.Auth == nil || authProfiles[inmate.Name] == vault.InBoxInmateProfile {
			continue
		}
		route := control.InmateRoute{
			Name:                inmate.Name,
			Upstream:            inmate.Auth.Upstream,
			Intercept:           inmate.Auth.Intercept,
			InterceptHosts:      append([]string(nil), inmate.Auth.InterceptHosts...),
			PlaceholderTokenURL: inmate.Auth.PlaceholderTokenURL,
			PathPrefix:          inmate.Auth.PathPrefix,
		}
		for _, credential := range inmate.Auth.Credentials {
			route.Credentials = append(route.Credentials, control.CredentialSpec{
				Variable:    credential.Variable,
				Header:      credential.Header,
				Prefix:      credential.Prefix,
				TokenURL:    credential.TokenURL,
				ClientID:    credential.ClientID,
				ExchangeURL: credential.ExchangeURL,
			})
		}
		profile.Inmates = append(profile.Inmates, route)
	}
	seen := map[string]bool{}
	for _, entry := range s.EgressEntries() {
		if seen[entry.Pattern] {
			continue
		}
		seen[entry.Pattern] = true
		profile.Egress = append(profile.Egress, entry.Pattern)
	}
	return profile
}

func (s *Session) resolvedMCPServers() []config.MCPServer {
	global := s.Global
	if s.IsHostlessMode() && !s.AllowGlobalMCP {
		global = nil
	}
	return config.ResolveMCPServers(s.Config, global)
}

// ActiveMCPServers returns resolved global and project MCP servers that apply
// to at least one inmate enabled in this session.
func (s *Session) ActiveMCPServers() []config.MCPServer {
	if len(s.Inmates) == 0 {
		return nil
	}
	resolved := s.resolvedMCPServers()
	if len(resolved) == 0 {
		return nil
	}
	var active []config.MCPServer
	for _, server := range resolved {
		for _, inmate := range s.Inmates {
			if inmate != nil && server.AppliesTo(inmate.Name, inmate.Inmate.Aliases) {
				active = append(active, server)
				break
			}
		}
	}
	return active
}

func (s *Session) inmateAuthProfiles() map[string]string {
	if s.Project == nil {
		return nil
	}
	profiles, _ := s.Project.InmateAuthProfiles()
	return profiles
}

func (s *Session) InmateUsesInBoxLogin(name string) bool {
	return s.inmateAuthProfiles()[name] == vault.InBoxInmateProfile
}

func (s *Session) ActiveInmateCredentials(ctx context.Context,
	client *control.Client) map[string]*plugin.Credential {
	active := map[string]*plugin.Credential{}
	if client == nil {
		return active
	}
	status, err := client.Status(ctx)
	if err != nil || status.Vault != control.VaultUnlocked {
		return active
	}
	profiles := s.inmateAuthProfiles()
	held := map[string]bool{}
	for _, credential := range status.InmateCredentials {
		held[vault.InmateCredentialKey(
			credential.Inmate, credential.Profile, credential.Variable)] = true
	}
	for _, inmate := range s.Inmates {
		if inmate.Auth == nil || profiles[inmate.Name] == vault.InBoxInmateProfile {
			continue
		}
		profile := vault.DefaultInmateProfile
		if selected := profiles[inmate.Name]; selected != "" {
			profile = selected
		}
		for index := range inmate.Auth.Credentials {
			spec := &inmate.Auth.Credentials[index]
			if held[vault.InmateCredentialKey(inmate.Name, profile, spec.Variable)] {
				active[inmate.Name] = spec
				break
			}
		}
	}
	return active
}
