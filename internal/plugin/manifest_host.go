package plugin

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"prison/internal/config"
)

// PluginsTable declares how an inmate installs its plugins inside the box.
type PluginsTable struct {
	MarketplaceCommand string `toml:"marketplace_command"`
	InstallCommand     string `toml:"install_command"`
	JSONFile           string `toml:"json_file"`
	JSONPath           string `toml:"json_path"`
}

// MCPTable declares where and in what format Prison writes `[[mcp.servers]]`
// entries inside the persisted home of an inmate.
type MCPTable struct {
	File   string `toml:"file"`
	Key    string `toml:"key"`
	Format string `toml:"format"`
}

// HostTable lists operations that prison runs on the host before a session.
// `Root` is relative to the home directory.
type HostTable struct {
	Root        string                  `toml:"root"`
	Copy        []string                `toml:"copy"`
	JSON        []HostJSONOperation     `toml:"json"`
	Environment []HostEnvironmentSource `toml:"environment"`
}

type HostJSONOperation struct {
	From           string            `toml:"from"`
	To             string            `toml:"to"`
	Keep           []string          `toml:"keep"`
	Append         map[string]string `toml:"append"`
	Set            map[string]string `toml:"set"`
	Remove         []string          `toml:"remove"`
	WhenAuth       string            `toml:"when_auth"`
	WhenCredential []string          `toml:"when_credential"`
}

// IsAuthPlumbing reports whether the operation only applies auth-mode or
// credential-specific patches to a box file with no host source file.
func (op HostJSONOperation) IsAuthPlumbing() bool {
	return op.From == "" &&
		(op.WhenAuth != "" || len(op.WhenCredential) > 0)
}

// HostEnvironmentSource copies one value from a host JSON file into the box
// environment. The value must match `Pattern` in full.
type HostEnvironmentSource struct {
	Name            string `toml:"name"`
	From            string `toml:"from"`
	Path            string `toml:"path"`
	Pattern         string `toml:"pattern"`
	compiledPattern *regexp.Regexp
}

func (s HostEnvironmentSource) matcher() (*regexp.Regexp, error) {
	if s.Pattern == "" {
		return nil, fmt.Errorf("host.environment.pattern is required")
	}
	if s.compiledPattern != nil && s.compiledPattern.String() == s.Pattern {
		return s.compiledPattern, nil
	}
	compiled, err := regexp.Compile(s.Pattern)
	if err != nil {
		return nil, fmt.Errorf(
			"host.environment.pattern %q is not a regular expression: %w",
			s.Pattern, err)
	}
	return compiled, nil
}

func (m *Manifest) validateHost() error {
	host := &m.Host
	if host.Root != "" {
		if err := requireHomeRelative(host.Root, "host.root"); err != nil {
			return err
		}
	}
	needsRoot := len(host.Copy) > 0
	for _, operation := range host.JSON {
		if operation.From != "" {
			needsRoot = true
		}
	}
	if needsRoot && host.Root == "" {
		return fmt.Errorf(
			"host.root is required because [persist] has no paths")
	}
	for _, entry := range host.Copy {
		trimmed := strings.TrimSuffix(entry, "/")
		if err := requireInsideRelative(trimmed, "host.copy"); err != nil {
			return err
		}
	}
	for _, operation := range host.JSON {
		if err := validateJSONOperation(operation); err != nil {
			return err
		}
	}
	for index := range host.Environment {
		if err := validateEnvironmentSource(&host.Environment[index]); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manifest) validatePlugins() error {
	if m.Plugins == nil {
		return nil
	}
	p := m.Plugins
	hasCommand := p.InstallCommand != "" || p.MarketplaceCommand != ""
	hasJSON := p.JSONFile != "" || p.JSONPath != ""
	if !hasCommand && !hasJSON {
		return fmt.Errorf(
			"[plugins] must set install_command or json_file and json_path")
	}
	if hasCommand && hasJSON {
		return fmt.Errorf(
			"[plugins] cannot combine install_command with json_file/json_path")
	}
	if hasCommand {
		err := requireLine(p.InstallCommand, "plugins.install_command")
		if err != nil {
			return err
		}
		if !strings.Contains(p.InstallCommand, "${plugin}") {
			return fmt.Errorf(
				"plugins.install_command must contain ${plugin}")
		}
		if p.MarketplaceCommand != "" {
			err := requireLine(
				p.MarketplaceCommand, "plugins.marketplace_command")
			if err != nil {
				return err
			}
			if !strings.Contains(p.MarketplaceCommand, "${marketplace}") {
				return fmt.Errorf(
					"plugins.marketplace_command must contain ${marketplace}")
			}
		}
		return nil
	}
	if err := requireInsideRelative(p.JSONFile, "plugins.json_file"); err != nil {
		return err
	}
	return requireDottedPath(p.JSONPath, "plugins.json_path")
}

func (m *Manifest) validateMCP() error {
	if m.MCP == nil {
		return nil
	}
	if err := requireInsideRelative(m.MCP.File, "mcp.file"); err != nil {
		return err
	}
	if err := requireDottedPath(m.MCP.Key, "mcp.key"); err != nil {
		return err
	}
	if _, ok := mcpDialects[m.MCP.Format]; ok {
		return nil
	}
	return fmt.Errorf("mcp.format %q must be one of %s, %s, %s, %s, %s",
		m.MCP.Format, MCPFormatStandard, MCPFormatClaude, MCPFormatCopilot,
		MCPFormatOpenCode, MCPFormatCodexTOML)
}

func validateJSONOperation(operation HostJSONOperation) error {
	if operation.From != "" {
		err := requireInsideRelative(operation.From, "host.json.from")
		if err != nil {
			return err
		}
	}
	if err := requireInsideRelative(operation.To, "host.json.to"); err != nil {
		return err
	}
	if operation.From == "" && len(operation.Keep) == 0 &&
		len(operation.Set) == 0 && len(operation.Append) == 0 &&
		len(operation.Remove) == 0 {
		return fmt.Errorf("the [[host.json]] entry for %q is empty. "+
			"Add `from`, `keep`, `set`, `append`, or `remove`", operation.To)
	}
	for _, key := range operation.Keep {
		if err := requireLine(key, "host.json.keep"); err != nil {
			return err
		}
	}
	for _, dotted := range operation.Remove {
		if err := requireDottedPath(dotted, "host.json.remove"); err != nil {
			return err
		}
	}
	if operation.WhenAuth != "" &&
		operation.WhenAuth != AuthModeBroker &&
		operation.WhenAuth != AuthModeInBox {
		return fmt.Errorf("host.json.when_auth %q must be %q or %q",
			operation.WhenAuth, AuthModeBroker, AuthModeInBox)
	}
	if operation.WhenAuth == AuthModeInBox && len(operation.WhenCredential) > 0 {
		return fmt.Errorf(
			"host.json.when_credential cannot be used with when_auth = %q",
			AuthModeInBox)
	}
	for _, variable := range operation.WhenCredential {
		if err := requireLine(variable, "host.json.when_credential"); err != nil {
			return err
		}
		if err := config.ValidateEnvironmentName(variable); err != nil {
			return fmt.Errorf("host.json.when_credential: %w", err)
		}
	}
	for _, named := range []struct {
		values map[string]string
		key    string
	}{
		{operation.Set, "host.json.set"},
		{operation.Append, "host.json.append"},
	} {
		for _, dotted := range slices.Sorted(maps.Keys(named.values)) {
			if err := requireDottedPath(dotted, named.key); err != nil {
				return err
			}
			if err := requireLine(named.values[dotted], named.key); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateEnvironmentSource(source *HostEnvironmentSource) error {
	if err := config.ValidateBoxEnvironmentName(source.Name); err != nil {
		return fmt.Errorf("host.environment.name: %w", err)
	}
	err := requireHomeRelative(source.From, "host.environment.from")
	if err != nil {
		return err
	}
	if homeRelativePath(source.From) == "." {
		return fmt.Errorf(
			"host.environment.from %q must be a file path", source.From)
	}
	if err := requireDottedPath(source.Path, "host.environment.path"); err != nil {
		return err
	}
	compiled, err := source.matcher()
	if err != nil {
		return err
	}
	source.compiledPattern = compiled
	return nil
}
