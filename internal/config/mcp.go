package config

import (
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
)

const (
	MCPTransportHTTP = "http"
	MCPTransportSSE  = "sse"
)

const brokerRouteSuffix = ".route.prison.internal"

// MCPConfig holds declarative MCP server definitions under `[[mcp.servers]]`.
type MCPConfig struct {
	Servers []MCPServer `toml:"servers"`
}

// MCPServer declares one box-safe MCP server (either remote HTTP/SSE backed
// by Prison's egress/secrets broker, or local stdio executed inside the box).
type MCPServer struct {
	Name      string            `toml:"name"`
	Enabled   *bool             `toml:"enabled"`
	URL       string            `toml:"url"`
	Transport string            `toml:"transport"`
	Secret    string            `toml:"secret"`
	Headers   map[string]string `toml:"headers"`
	Command   string            `toml:"command"`
	Args      []string          `toml:"args"`
	Env       map[string]string `toml:"env"`
	Secrets   []string          `toml:"secrets"`
	Inmates   []string          `toml:"inmates"`
}

func (s MCPServer) IsEnabled() bool {
	return s.Enabled == nil || *s.Enabled
}

func (s MCPServer) IsRemote() bool {
	return s.URL != ""
}

func (s MCPServer) EffectiveTransport() string {
	if s.Transport != "" {
		return s.Transport
	}
	return MCPTransportHTTP
}

// EgressHostPattern returns the egress allowlist pattern needed for a remote
// HTTPS MCP server, or empty for stdio servers and internal broker routes.
func (s MCPServer) EgressHostPattern() string {
	if s.URL == "" {
		return ""
	}
	parsed, err := url.Parse(s.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	port := parsed.Port()
	if port == "" || port == "443" {
		return host
	}
	return net.JoinHostPort(host, port)
}

// RequiredSecrets returns all Prison vault secret names referenced by this server.
func (s MCPServer) RequiredSecrets() []string {
	var names []string
	if s.Secret != "" {
		names = append(names, s.Secret)
	}
	for _, name := range s.Secrets {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// AppliesTo reports whether the server should be rendered for `inmateName`
// (or any of its `aliases`). An empty `Inmates` list applies to every inmate.
func (s MCPServer) AppliesTo(inmateName string, aliases []string) bool {
	if len(s.Inmates) == 0 {
		return true
	}
	for _, target := range s.Inmates {
		if target == inmateName || slices.Contains(aliases, target) {
			return true
		}
	}
	return false
}

var blockedMCPCredentialHeaders = map[string]bool{
	"authorization":       true,
	"x-api-key":           true,
	"api-key":             true,
	"x-goog-api-key":      true,
	"proxy-authorization": true,
}

func validateMCPConfig(mcp MCPConfig) error {
	seen := map[string]bool{}
	for index, server := range mcp.Servers {
		prefix := fmt.Sprintf("mcp.servers[%d]", index)
		if err := ValidateName("mcp server", server.Name); err != nil {
			return fmt.Errorf("%s: %w", prefix, err)
		}
		if seen[server.Name] {
			return fmt.Errorf("mcp.servers has duplicate server name %q", server.Name)
		}
		seen[server.Name] = true
		if err := validateMCPServer(server); err != nil {
			return fmt.Errorf("mcp server %q: %w", server.Name, err)
		}
	}
	return nil
}

func validateMCPServer(server MCPServer) error {
	for _, inmate := range server.Inmates {
		if err := ValidateName("inmate", inmate); err != nil {
			return fmt.Errorf("inmates: %w", err)
		}
	}
	// A project may disable a globally declared server with only `name` + `enabled = false`.
	if !server.IsEnabled() && server.URL == "" && server.Command == "" {
		return nil
	}
	for _, secretName := range server.Secrets {
		if err := validateMCPSecretName(secretName); err != nil {
			return err
		}
	}
	hasURL := server.URL != ""
	hasCommand := server.Command != ""
	if hasURL == hasCommand {
		return fmt.Errorf("must set exactly one of `url` or `command`")
	}
	if hasURL {
		return validateRemoteMCPServer(server)
	}
	return validateStdioMCPServer(server)
}

func validateRemoteMCPServer(server MCPServer) error {
	if len(server.Args) > 0 || len(server.Env) > 0 {
		return fmt.Errorf("remote MCP server cannot set `args` or `env`")
	}
	if err := validateMCPURL(server.URL); err != nil {
		return err
	}
	if server.Transport != "" &&
		server.Transport != MCPTransportHTTP &&
		server.Transport != MCPTransportSSE {
		return fmt.Errorf("transport %q must be %q or %q",
			server.Transport, MCPTransportHTTP, MCPTransportSSE)
	}
	if server.Secret != "" {
		if err := validateMCPSecretName(server.Secret); err != nil {
			return err
		}
	}
	for _, header := range slices.Sorted(maps.Keys(server.Headers)) {
		if err := requireCleanLine("headers key", header); err != nil {
			return err
		}
		if err := requireCleanLine("headers."+header, server.Headers[header]); err != nil {
			return err
		}
		if server.Secret != "" && blockedMCPCredentialHeaders[strings.ToLower(strings.TrimSpace(header))] {
			return fmt.Errorf("header %q cannot be set alongside `secret` (the broker injects credentials)", header)
		}
	}
	return nil
}

func validateStdioMCPServer(server MCPServer) error {
	if server.Transport != "" || len(server.Headers) > 0 {
		return fmt.Errorf("stdio MCP server cannot set `transport` or `headers`")
	}
	if server.Secret != "" {
		return fmt.Errorf("stdio MCP server cannot set `secret`; use `secrets = [...]`")
	}
	if err := requireCleanLine("command", server.Command); err != nil {
		return err
	}
	for _, arg := range server.Args {
		if err := requireCleanLine("args", arg); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(server.Env)) {
		if err := ValidateBoxEnvironmentName(name); err != nil {
			return fmt.Errorf("env: %w", err)
		}
		if err := requireSingleLine("env."+name, server.Env[name]); err != nil {
			return err
		}
	}
	return nil
}

func validateMCPURL(raw string) error {
	if err := requireCleanLine("url", raw); err != nil {
		return err
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" {
		return fmt.Errorf("url %q is not a valid URL", raw)
	}
	if parsed.User != nil {
		return fmt.Errorf("url %q must not contain credentials", raw)
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	switch parsed.Scheme {
	case "https":
		return nil
	case "http":
		if strings.HasSuffix(host, brokerRouteSuffix) {
			return nil
		}
		return fmt.Errorf("url %q must use https:// (or an internal %s route)", raw, brokerRouteSuffix)
	default:
		return fmt.Errorf("url %q must use https://", raw)
	}
}

func validateMCPSecretName(name string) error {
	if err := ValidateName("secret", name); err != nil {
		return err
	}
	if name == secretNameTheBrokerUses {
		return fmt.Errorf("secret name %q is reserved for the broker", name)
	}
	return nil
}
