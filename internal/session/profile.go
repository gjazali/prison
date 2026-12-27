package session

import (
	"context"
	"fmt"
	"time"

	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/plugin"
	"prison/internal/policy"
	"prison/internal/vault"
)

// EgressEntry records a canonical egress host pattern and the configuration
// source that contributes it to a session.
type EgressEntry struct {
	Pattern string
	Source  string
}

// EgressEntries resolves the source-tagged egress host patterns contributed by
// enabled inmates, project configuration, and active remote MCP servers.
func (s *Session) EgressEntries() ([]EgressEntry, error) {
	authProfiles, err := s.inmateAuthProfiles()
	if err != nil {
		return nil, err
	}
	return s.egressEntriesForProfiles(authProfiles), nil
}

func (s *Session) egressEntriesForProfiles(
	authProfiles map[string]string,
) []EgressEntry {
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
		if inmate == nil {
			continue
		}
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

func (s *Session) Profile() (*control.Profile, error) {
	authProfiles, err := s.inmateAuthProfiles()
	if err != nil {
		return nil, err
	}
	profile := &control.Profile{Written: time.Now()}
	for _, inmate := range s.Inmates {
		if !inmateUsesBrokerAuth(inmate, authProfiles) {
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
	for _, entry := range s.egressEntriesForProfiles(authProfiles) {
		if seen[entry.Pattern] {
			continue
		}
		seen[entry.Pattern] = true
		profile.Egress = append(profile.Egress, entry.Pattern)
	}
	return profile, nil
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
			if inmate != nil &&
				server.AppliesTo(inmate.Name, inmate.Inmate.Aliases) {
				active = append(active, server)
				break
			}
		}
	}
	return active
}

func (s *Session) inmateAuthProfiles() (map[string]string, error) {
	if s.Project == nil {
		return nil, nil
	}
	return s.Project.InmateAuthProfiles()
}

func inmateUsesBrokerAuth(
	inmate *plugin.Inmate, profiles map[string]string,
) bool {
	return inmate != nil && inmate.Auth != nil &&
		profiles[inmate.Name] != vault.InBoxInmateProfile
}

func hasBrokerAuthInmates(
	inmates []*plugin.Inmate, profiles map[string]string,
) bool {
	for _, inmate := range inmates {
		if inmateUsesBrokerAuth(inmate, profiles) {
			return true
		}
	}
	return false
}

func selectedAuthProfile(profiles map[string]string, inmateName string) string {
	if selected := profiles[inmateName]; selected != "" {
		return selected
	}
	return vault.DefaultInmateProfile
}

func heldInmateCredentials(
	credentials []control.InmateCredential,
) map[string]bool {
	held := make(map[string]bool, len(credentials))
	for _, credential := range credentials {
		held[vault.InmateCredentialKey(
			credential.Inmate, credential.Profile, credential.Variable)] = true
	}
	return held
}

func matchInmateCredential(
	inmate *plugin.Inmate, profile string, held map[string]bool,
) *plugin.Credential {
	if inmate == nil || inmate.Auth == nil ||
		profile == vault.InBoxInmateProfile {
		return nil
	}
	for index := range inmate.Auth.Credentials {
		spec := &inmate.Auth.Credentials[index]
		if held[vault.InmateCredentialKey(inmate.Name, profile, spec.Variable)] {
			return spec
		}
	}
	return nil
}

func (s *Session) matchActiveInmateCredentials(
	profiles map[string]string, status *control.Status,
) map[string]*plugin.Credential {
	active := map[string]*plugin.Credential{}
	if status == nil || status.Vault != control.VaultUnlocked {
		return active
	}
	held := heldInmateCredentials(status.InmateCredentials)
	for _, inmate := range s.Inmates {
		if !inmateUsesBrokerAuth(inmate, profiles) {
			continue
		}
		profile := selectedAuthProfile(profiles, inmate.Name)
		if spec := matchInmateCredential(inmate, profile, held); spec != nil {
			active[inmate.Name] = spec
		}
	}
	return active
}

func (s *Session) activeInmateCredentialsForProfiles(
	ctx context.Context,
	client control.BrokerControl,
	profiles map[string]string,
) (map[string]*plugin.Credential, error) {
	if client == nil || !hasBrokerAuthInmates(s.Inmates, profiles) {
		return map[string]*plugin.Credential{}, nil
	}
	status, err := client.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot read the broker status: %w", err)
	}
	return s.matchActiveInmateCredentials(profiles, status), nil
}

func (s *Session) ActiveInmateCredentials(ctx context.Context,
	client control.BrokerControl) (map[string]*plugin.Credential, error) {
	profiles, err := s.inmateAuthProfiles()
	if err != nil {
		return nil, err
	}
	return s.activeInmateCredentialsForProfiles(ctx, client, profiles)
}
