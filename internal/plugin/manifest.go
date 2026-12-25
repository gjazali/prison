// Package plugin reads inmate manifests, tracks approval status, and
// runs declarative host operations.
package plugin

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"prison/internal/config"
	"prison/internal/policy"
)

const ManifestFileName = "inmate.toml"

// PersistedRoot is the only box directory kept when a box is destroyed.
const PersistedRoot = "/home/dev"

const DefaultDockerfile = "Dockerfile"

const (
	AuthModeBroker = "broker"
	AuthModeInBox  = "in-box"
)

const (
	MCPFormatStandard  = "standard"
	MCPFormatClaude    = "claude"
	MCPFormatCopilot   = "copilot"
	MCPFormatOpenCode  = "opencode"
	MCPFormatCodexTOML = "codex-toml"
)

type Manifest struct {
	Inmate      InmateTable    `toml:"inmate"`
	Image       ImageTable     `toml:"image"`
	Command     CommandTable   `toml:"command"`
	Auth        *AuthTable     `toml:"auth"`
	Persist     PersistTable   `toml:"persist"`
	Environment map[string]any `toml:"environment"`
	Egress      EgressTable    `toml:"egress"`
	Hooks       HooksTable     `toml:"hooks"`
	Host        HostTable      `toml:"host"`
	Plugins     *PluginsTable  `toml:"plugins"`
	MCP         *MCPTable      `toml:"mcp"`
}

type InmateTable struct {
	Name        string   `toml:"name"`
	Description string   `toml:"description"`
	Aliases     []string `toml:"aliases"`
}

type ImageTable struct {
	Foundation string   `toml:"foundation"`
	Dockerfile string   `toml:"dockerfile"`
	VersionArg string   `toml:"version_arg"`
	MovingTags []string `toml:"moving_tags"`
}

type CommandTable struct {
	Run    string `toml:"run"`
	Unsafe string `toml:"unsafe"`
}

type PersistTable struct {
	Paths []string `toml:"paths"`
}

type EgressTable struct {
	Hosts []string `toml:"hosts"`
}

type HooksTable struct {
	BoxCommand string `toml:"box_command"`
	HostConfig string `toml:"host_config"`
}

var acceptedKeys = map[string][]string{
	"": {
		"inmate", "image", "command", "auth", "persist", "environment",
		"egress", "hooks", "host", "plugins", "mcp",
	},
	"inmate":  {"name", "description", "aliases"},
	"image":   {"foundation", "dockerfile", "version_arg", "moving_tags"},
	"command": {"run", "unsafe"},
	"auth": {
		"upstream", "intercept", "intercept_hosts", "placeholder_token_url",
		"path_prefix", "base_url_variable", "token_variable", "credentials",
		"in_box",
	},
	"auth.in_box": {"hosts"},
	"auth.credentials": {
		"variable", "header", "prefix", "token_url", "client_id",
		"exchange_url", "base_url_variable", "token_variable", "environment",
	},
	"persist": {"paths"},
	"egress":  {"hosts"},
	// `host_config` stays decoded on `HooksTable` for migration errors only.
	"hooks": {"box_command"},
	"host":  {"root", "copy", "json", "environment"},
	"host.json": {
		"from", "to", "keep", "append", "set", "remove", "when_auth",
		"when_credential",
	},
	"host.environment": {"name", "from", "path", "pattern"},
	"plugins": {
		"marketplace_command", "install_command", "json_file", "json_path",
	},
	"mcp": {"file", "key", "format"},
}

var arrayTables = map[string]bool{
	"auth.credentials": true,
	"host.json":        true,
	"host.environment": true,
}

func ParseManifest(data []byte) (*Manifest, error) {
	manifest := &Manifest{}
	metadata, err := toml.Decode(string(data), manifest)
	if err != nil {
		return nil, fmt.Errorf("the manifest is not valid TOML: %w", err)
	}
	if err := refuseUnknownKeys(metadata); err != nil {
		return nil, err
	}
	manifest.applyDefaults()
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	return manifest, nil
}

func refuseUnknownKeys(metadata toml.MetaData) error {
	return config.RefuseUnknownTOMLKeys(
		metadata, acceptedKeys, arrayTables, "the manifest")
}

func (m *Manifest) applyDefaults() {
	if m.Inmate.Description == "" {
		m.Inmate.Description = m.Inmate.Name
	}
	if m.Image.Dockerfile == "" {
		m.Image.Dockerfile = DefaultDockerfile
	}
	if m.Auth != nil && m.Auth.PathPrefix == "" {
		m.Auth.PathPrefix = "/"
	}
	if m.Host.Root == "" && len(m.Persist.Paths) > 0 {
		first := m.Persist.Paths[0]
		if strings.HasPrefix(first, PersistedRoot) {
			m.Host.Root = "~" + strings.TrimPrefix(first, PersistedRoot)
		}
	}
	if m.MCP != nil {
		if m.MCP.Format == "" {
			m.MCP.Format = MCPFormatStandard
		}
		if m.MCP.Key == "" {
			m.MCP.Key = defaultMCPKey(m.MCP.Format)
		}
	}
}

// Validate expects `applyDefaults` to run first.
func (m *Manifest) Validate() error {
	if err := config.ValidateName("inmate", m.Inmate.Name); err != nil {
		return err
	}
	if err := requireLine(
		m.Inmate.Description, "inmate.description"); err != nil {
		return err
	}
	if err := m.validateAliases(); err != nil {
		return err
	}
	if err := m.validateImage(); err != nil {
		return err
	}
	if err := m.validateCommand(); err != nil {
		return err
	}
	if err := m.validateAuth(); err != nil {
		return err
	}
	if err := m.validatePersist(); err != nil {
		return err
	}
	if err := m.validateEnvironment(); err != nil {
		return err
	}
	if err := m.validateEgress(); err != nil {
		return err
	}
	if err := m.validateHooks(); err != nil {
		return err
	}
	if err := m.validateHost(); err != nil {
		return err
	}
	if err := m.validatePlugins(); err != nil {
		return err
	}
	return m.validateMCP()
}

func (m *Manifest) validateAliases() error {
	taken := map[string]bool{m.Inmate.Name: true}
	for _, alias := range m.Inmate.Aliases {
		if err := config.ValidateName("inmate alias", alias); err != nil {
			return err
		}
		if reservedNames[alias] {
			return fmt.Errorf(
				"the alias %q is taken by a prison command", alias)
		}
		if taken[alias] {
			return fmt.Errorf("the alias %q is a duplicate", alias)
		}
		taken[alias] = true
	}
	return nil
}

func (m *Manifest) validateImage() error {
	if m.Image.Foundation != "" {
		if err := requireLine(
			m.Image.Foundation, "image.foundation"); err != nil {
			return err
		}
	}
	if m.Image.VersionArg != "" {
		if err := config.ValidateBoxEnvironmentName(
			m.Image.VersionArg); err != nil {
			return fmt.Errorf("image.version_arg: %w", err)
		}
	}
	if len(m.Image.MovingTags) > 0 && m.Image.VersionArg == "" {
		return fmt.Errorf("image.moving_tags needs image.version_arg")
	}
	for _, tag := range m.Image.MovingTags {
		if err := config.ValidateInmateVersion(tag); err != nil {
			return fmt.Errorf("image.moving_tags: %w", err)
		}
	}
	return requireInsideRelative(m.Image.Dockerfile, "image.dockerfile")
}

func (m *Manifest) validateCommand() error {
	if strings.TrimSpace(m.Command.Run) == "" {
		return fmt.Errorf("command.run is required")
	}
	if err := requireLine(m.Command.Run, "command.run"); err != nil {
		return err
	}
	if m.Command.Unsafe == "" {
		return nil
	}
	return requireLine(m.Command.Unsafe, "command.unsafe")
}

func (m *Manifest) validatePersist() error {
	for _, guestPath := range m.Persist.Paths {
		if err := requireLine(guestPath, "persist.paths"); err != nil {
			return err
		}
		if !strings.HasPrefix(guestPath, PersistedRoot+"/") {
			return fmt.Errorf("persist path %q must be under %s/",
				guestPath, PersistedRoot)
		}
		if hasClimbingSegment(guestPath) {
			return fmt.Errorf(
				"persist path %q must not contain `..`", guestPath)
		}
	}
	return nil
}

func (m *Manifest) validateEnvironment() error {
	for _, name := range slices.Sorted(maps.Keys(m.Environment)) {
		if err := config.ValidateBoxEnvironmentName(name); err != nil {
			return fmt.Errorf("[environment]: %w", err)
		}
		if _, err := config.FormatEnvironmentValue(
			"environment."+name, m.Environment[name]); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manifest) validateEgress() error {
	for _, host := range m.Egress.Hosts {
		if err := requireLine(host, "egress.hosts"); err != nil {
			return err
		}
		if _, err := policy.ParsePattern(host); err != nil {
			return fmt.Errorf("egress.hosts: %w", err)
		}
	}
	return nil
}

func (m *Manifest) validateHooks() error {
	if m.Hooks.HostConfig != "" {
		return fmt.Errorf(
			"hooks.host_config is not supported. Use a [host] table")
	}
	if m.Hooks.BoxCommand == "" {
		return nil
	}
	return requireLine(m.Hooks.BoxCommand, "hooks.box_command")
}

func (m *Manifest) EnvironmentAssignments() []string {
	return mapEnvironmentAssignments(m.Environment)
}

func mapEnvironmentAssignments(values map[string]any) []string {
	assignments := make([]string, 0, len(values))
	for _, name := range slices.Sorted(maps.Keys(values)) {
		text, err := config.FormatEnvironmentValue(name, values[name])
		if err != nil {
			continue
		}
		assignments = append(assignments, name+"="+text)
	}
	return assignments
}

func requireLine(value, key string) error {
	return config.RequireLine(key, value)
}

func requireInsideRelative(value, key string) error {
	_, err := config.ValidateRelativePath(key, value)
	return err
}

func requireHomeRelative(value, key string) error {
	if err := requireLine(value, key); err != nil {
		return err
	}
	relative := homeRelativePath(value)
	if relative == "." {
		return nil
	}
	_, err := config.ValidateRelativePath(key, relative)
	return err
}

func homeRelativePath(value string) string {
	trimmed := strings.TrimPrefix(value, "~")
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" {
		return "."
	}
	return trimmed
}

func requireDottedPath(value, key string) error {
	if err := requireLine(value, key); err != nil {
		return err
	}
	for _, segment := range strings.Split(value, ".") {
		if segment == "" {
			return fmt.Errorf("%s %q has an empty segment", key, value)
		}
	}
	return nil
}

func hasClimbingSegment(value string) bool {
	return slices.Contains(strings.Split(value, "/"), "..")
}
