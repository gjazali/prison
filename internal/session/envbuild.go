package session

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"prison/internal/broker/control"
	"prison/internal/broker/protocol"
	"prison/internal/plugin"
)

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
func (s *Session) ExecEnvironment(ctx context.Context,
	client control.BrokerControl, term string) ([]string, error) {
	collected := newAssignments()
	collected.set("LANG", "C.UTF-8")
	for _, inmate := range s.Inmates {
		if inmate == nil {
			continue
		}
		for _, assignment := range inmate.EnvironmentAssignments() {
			collected.add(assignment)
		}
	}
	for _, inmate := range s.Inmates {
		if inmate == nil {
			continue
		}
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
	authProfiles, err := s.inmateAuthProfiles()
	if err != nil {
		return nil, err
	}
	activeCredentials, err := s.activeInmateCredentialsForProfiles(
		ctx, client, authProfiles)
	if err != nil {
		return nil, err
	}
	for _, inmate := range s.Inmates {
		if !inmateUsesBrokerAuth(inmate, authProfiles) {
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
		if color := s.GetEnv("COLORTERM"); color != "" {
			collected.set("COLORTERM", color)
		}
	}
	return collected.sorted(), nil
}

type assignments map[string]string

func newAssignments() assignments {
	return assignments{}
}

func (a assignments) set(name, value string) {
	if name == "" {
		return
	}
	a[name] = value
}

func (a assignments) add(assignment string) {
	name, value, found := strings.Cut(assignment, "=")
	if !found {
		return
	}
	a.set(name, value)
}

func (a assignments) sorted() []string {
	names := slices.Sorted(maps.Keys(a))
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, name+"="+a[name])
	}
	return out
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}
