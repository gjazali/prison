// Package plugin reads inmate manifests, tracks approval status, and
// runs declarative host operations.
package plugin

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"

	"prison/internal/config"
	"prison/internal/policy"
)

const ManifestFileName = "inmate.toml"

// PersistedRoot is the only box directory that is kept when the box is
// destroyed.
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

// AuthTable describes the upstream that the broker proxies for the inmate.
type AuthTable struct {
	Upstream            string          `toml:"upstream"`
	Intercept           bool            `toml:"intercept"`
	InterceptHosts      []string        `toml:"intercept_hosts"`
	PlaceholderTokenURL string          `toml:"placeholder_token_url"`
	PathPrefix          string          `toml:"path_prefix"`
	BaseURLVariable     string          `toml:"base_url_variable"`
	TokenVariable       string          `toml:"token_variable"`
	Credentials         []Credential    `toml:"credentials"`
	InBox               *InBoxAuthTable `toml:"in_box"`
}

// InBoxAuthTable holds settings used when the user opts into in-box login.
type InBoxAuthTable struct {
	Hosts []string `toml:"hosts"`
}

// Credential is one stored credential that can authenticate the inmate.
type Credential struct {
	Variable        string         `toml:"variable"`
	Header          string         `toml:"header"`
	Prefix          string         `toml:"prefix"`
	TokenURL        string         `toml:"token_url"`
	ClientID        string         `toml:"client_id"`
	ExchangeURL     string         `toml:"exchange_url"`
	BaseURLVariable string         `toml:"base_url_variable"`
	TokenVariable   string         `toml:"token_variable"`
	Environment     map[string]any `toml:"environment"`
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

// PluginsTable declares how the inmate installs its own plugins inside the box
// (either via CLI commands or via a JSON array in its persisted home).
type PluginsTable struct {
	MarketplaceCommand string `toml:"marketplace_command"`
	InstallCommand     string `toml:"install_command"`
	JSONFile           string `toml:"json_file"`
	JSONPath           string `toml:"json_path"`
}

// MCPTable declares where and in what format Prison renders declarative
// `[[mcp.servers]]` entries inside the inmate's persisted home.
type MCPTable struct {
	File   string `toml:"file"`
	Key    string `toml:"key"`
	Format string `toml:"format"`
}

// HostTable lists the operations that prison runs on the host before a
// session. Root is relative to the home directory.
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
// credential-specific patches to a box file rather than importing user
// configuration from the host.
func (op HostJSONOperation) IsAuthPlumbing() bool {
	return op.From == "" && (op.WhenAuth != "" || len(op.WhenCredential) > 0)
}

// HostEnvironmentSource copies one value from a host JSON file into the
// box environment. The value must match Pattern in full.
type HostEnvironmentSource struct {
	Name    string `toml:"name"`
	From    string `toml:"from"`
	Path    string `toml:"path"`
	Pattern string `toml:"pattern"`
}

var acceptedKeys = map[string][]string{
	"": {"inmate", "image", "command", "auth", "persist", "environment",
		"egress", "hooks", "host", "plugins", "mcp"},
	"inmate":           {"name", "description", "aliases"},
	"image":            {"foundation", "dockerfile", "version_arg", "moving_tags"},
	"command":          {"run", "unsafe"},
	"auth":             {"upstream", "intercept", "intercept_hosts", "placeholder_token_url", "path_prefix", "base_url_variable", "token_variable", "credentials", "in_box"},
	"auth.in_box":      {"hosts"},
	"auth.credentials": {"variable", "header", "prefix", "token_url", "client_id", "exchange_url", "base_url_variable", "token_variable", "environment"},
	"persist":          {"paths"},
	"egress":           {"hosts"},
	"hooks":            {"box_command"},
	"host":             {"root", "copy", "json", "environment"},
	"host.json":        {"from", "to", "keep", "append", "set", "remove", "when_auth", "when_credential"},
	"host.environment": {"name", "from", "path", "pattern"},
	"plugins":          {"marketplace_command", "install_command", "json_file", "json_path"},
	"mcp":              {"file", "key", "format"},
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
	if err := refuseUnknownKeys(metadata.Undecoded()); err != nil {
		return nil, err
	}
	manifest.applyDefaults()
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	return manifest, nil
}

func refuseUnknownKeys(undecoded []toml.Key) error {
	if len(undecoded) == 0 {
		return nil
	}
	dotted := make([]string, 0, len(undecoded))
	for _, key := range undecoded {
		dotted = append(dotted, key.String())
	}
	sort.Strings(dotted)
	first := dotted[0]
	isTable := false
	for _, other := range dotted[1:] {
		if strings.HasPrefix(other, first+".") {
			isTable = true
			break
		}
	}
	parts := strings.Split(first, ".")
	for depth := len(parts) - 1; depth >= 0; depth-- {
		prefix := strings.Join(parts[:depth], ".")
		accepted, known := acceptedKeys[prefix]
		if !known {
			continue
		}
		listed := strings.Join(accepted, ", ")
		if isTable || depth < len(parts)-1 {
			return fmt.Errorf("unknown table %s in %s. Use one of %s",
				tableName(strings.Join(parts[:depth+1], ".")),
				tableName(prefix), listed)
		}
		return fmt.Errorf("unknown key %q in %s. Use one of %s",
			parts[depth], tableName(prefix), listed)
	}
	return fmt.Errorf("unknown key %q in the manifest", first)
}

func tableName(prefix string) string {
	if prefix == "" {
		return "the manifest"
	}
	if arrayTables[prefix] {
		return "[[" + prefix + "]]"
	}
	return "[" + prefix + "]"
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
			switch m.MCP.Format {
			case MCPFormatOpenCode:
				m.MCP.Key = "mcp"
			case MCPFormatCodexTOML:
				m.MCP.Key = "mcp_servers"
			default:
				m.MCP.Key = "mcpServers"
			}
		}
	}
}

// Validate expects `applyDefaults` to run first.
func (m *Manifest) Validate() error {
	if err := config.ValidateName("inmate", m.Inmate.Name); err != nil {
		return err
	}
	if err := requireLine(m.Inmate.Description, "inmate.description"); err != nil {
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
			return fmt.Errorf("the alias %q is taken by a prison command", alias)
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
		if err := requireLine(m.Image.Foundation, "image.foundation"); err != nil {
			return err
		}
	}
	if m.Image.VersionArg != "" {
		if err := config.ValidateBoxEnvironmentName(m.Image.VersionArg); err != nil {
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

func (m *Manifest) validateAuth() error {
	if m.Auth == nil {
		return nil
	}
	if m.Auth.Upstream == "" && len(m.Auth.InterceptHosts) == 0 {
		return fmt.Errorf("auth.upstream or auth.intercept_hosts is required")
	}
	if m.Auth.Upstream != "" {
		if err := requireLine(m.Auth.Upstream, "auth.upstream"); err != nil {
			return err
		}
		pattern, err := policy.ParsePattern(m.Auth.Upstream)
		if err != nil || pattern.Wildcard || pattern.AllPorts {
			return fmt.Errorf("auth.upstream %q must be host or host:port", m.Auth.Upstream)
		}
	}
	for _, host := range m.Auth.InterceptHosts {
		if err := requireLine(host, "auth.intercept_hosts"); err != nil {
			return err
		}
		pattern, err := policy.ParsePattern(host)
		if err != nil {
			return fmt.Errorf("auth.intercept_hosts: %w", err)
		}
		if pattern.AllPorts {
			return fmt.Errorf("auth.intercept_hosts %q cannot use `:*`", host)
		}
		if pattern.Wildcard && !strings.Contains(pattern.Host, ".") {
			return fmt.Errorf("auth.intercept_hosts %q wildcard domain is too broad", host)
		}
	}
	if m.Auth.PlaceholderTokenURL != "" {
		if err := requireLine(m.Auth.PlaceholderTokenURL, "auth.placeholder_token_url"); err != nil {
			return err
		}
		parsed, err := url.Parse(m.Auth.PlaceholderTokenURL)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.Path == "" {
			return fmt.Errorf("auth.placeholder_token_url %q must be an https:// URL with a path",
				m.Auth.PlaceholderTokenURL)
		}
	}
	if !strings.HasPrefix(m.Auth.PathPrefix, "/") {
		return fmt.Errorf("auth.path_prefix %q must start with `/`", m.Auth.PathPrefix)
	}
	if err := requireLine(m.Auth.PathPrefix, "auth.path_prefix"); err != nil {
		return err
	}
	hasIntercept := m.Auth.Intercept || len(m.Auth.InterceptHosts) > 0
	for _, named := range []struct {
		value, key string
	}{
		{m.Auth.BaseURLVariable, "auth.base_url_variable"},
		{m.Auth.TokenVariable, "auth.token_variable"},
	} {
		if named.value == "" && hasIntercept {
			continue
		}
		if err := requireLine(named.value, named.key); err != nil {
			return err
		}
		if err := config.ValidateEnvironmentName(named.value); err != nil {
			return fmt.Errorf("%s: %w", named.key, err)
		}
	}
	if len(m.Auth.Credentials) == 0 {
		return fmt.Errorf("[[auth.credentials]] must have at least one entry")
	}
	for _, credential := range m.Auth.Credentials {
		if err := requireLine(credential.Variable, "auth.credentials.variable"); err != nil {
			return err
		}
		if err := config.ValidateEnvironmentName(credential.Variable); err != nil {
			return fmt.Errorf("auth.credentials.variable: %w", err)
		}
		if err := requireLine(credential.Header, "auth.credentials.header"); err != nil {
			return err
		}
		if strings.ContainsAny(credential.Prefix, "\r\n") {
			return fmt.Errorf("auth.credentials.prefix must be a single line")
		}
		if credential.TokenURL != "" {
			if err := requireLine(credential.TokenURL, "auth.credentials.token_url"); err != nil {
				return err
			}
			parsed, err := url.Parse(credential.TokenURL)
			if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
				return fmt.Errorf("auth.credentials.token_url %q must be an https:// URL",
					credential.TokenURL)
			}
		}
		if credential.ClientID != "" {
			if credential.TokenURL == "" {
				return fmt.Errorf("auth.credentials.client_id needs auth.credentials.token_url")
			}
			if err := requireLine(credential.ClientID, "auth.credentials.client_id"); err != nil {
				return err
			}
		}
		if credential.ExchangeURL != "" {
			if credential.TokenURL != "" {
				return fmt.Errorf("auth.credentials.exchange_url cannot be combined with auth.credentials.token_url")
			}
			if err := requireLine(credential.ExchangeURL, "auth.credentials.exchange_url"); err != nil {
				return err
			}
			parsed, err := url.Parse(credential.ExchangeURL)
			if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
				return fmt.Errorf("auth.credentials.exchange_url %q must be an https:// URL",
					credential.ExchangeURL)
			}
		}
		for _, named := range []struct {
			value, key string
		}{
			{credential.BaseURLVariable, "auth.credentials.base_url_variable"},
			{credential.TokenVariable, "auth.credentials.token_variable"},
		} {
			if named.value == "" {
				continue
			}
			if err := requireLine(named.value, named.key); err != nil {
				return err
			}
			if err := config.ValidateEnvironmentName(named.value); err != nil {
				return fmt.Errorf("%s: %w", named.key, err)
			}
		}
		for _, name := range sortedKeys(credential.Environment) {
			if err := config.ValidateBoxEnvironmentName(name); err != nil {
				return fmt.Errorf("auth.credentials.environment: %w", err)
			}
			if _, err := environmentValueText(credential.Environment[name]); err != nil {
				return fmt.Errorf("auth.credentials.environment.%s %w", name, err)
			}
		}
	}
	if m.Auth.InBox != nil {
		for _, host := range m.Auth.InBox.Hosts {
			if err := requireLine(host, "auth.in_box.hosts"); err != nil {
				return err
			}
			if _, err := policy.ParsePattern(host); err != nil {
				return fmt.Errorf("auth.in_box.hosts: %w", err)
			}
		}
	}
	return nil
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
			return fmt.Errorf("persist path %q must not contain `..`", guestPath)
		}
	}
	return nil
}

func (m *Manifest) validateEnvironment() error {
	for _, name := range sortedKeys(m.Environment) {
		if err := config.ValidateBoxEnvironmentName(name); err != nil {
			return fmt.Errorf("[environment]: %w", err)
		}
		if _, err := environmentValueText(m.Environment[name]); err != nil {
			return fmt.Errorf("environment.%s %w", name, err)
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
		return fmt.Errorf("hooks.host_config is not supported. Use a [host] table")
	}
	if m.Hooks.BoxCommand == "" {
		return nil
	}
	return requireLine(m.Hooks.BoxCommand, "hooks.box_command")
}

func (m *Manifest) validateHost() error {
	host := m.Host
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
		return fmt.Errorf("host.root is required because [persist] has no paths")
	}
	for _, entry := range host.Copy {
		if err := requireInsideRelative(strings.TrimSuffix(entry, "/"), "host.copy"); err != nil {
			return err
		}
	}
	for _, operation := range host.JSON {
		if err := validateJSONOperation(operation); err != nil {
			return err
		}
	}
	for _, source := range host.Environment {
		if err := validateEnvironmentSource(source); err != nil {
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
		return fmt.Errorf("[plugins] must set install_command or json_file and json_path")
	}
	if hasCommand && hasJSON {
		return fmt.Errorf("[plugins] cannot combine install_command with json_file/json_path")
	}
	if hasCommand {
		if err := requireLine(p.InstallCommand, "plugins.install_command"); err != nil {
			return err
		}
		if !strings.Contains(p.InstallCommand, "${plugin}") {
			return fmt.Errorf("plugins.install_command must contain ${plugin}")
		}
		if p.MarketplaceCommand != "" {
			if err := requireLine(p.MarketplaceCommand, "plugins.marketplace_command"); err != nil {
				return err
			}
			if !strings.Contains(p.MarketplaceCommand, "${marketplace}") {
				return fmt.Errorf("plugins.marketplace_command must contain ${marketplace}")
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
	switch m.MCP.Format {
	case MCPFormatStandard, MCPFormatClaude, MCPFormatCopilot, MCPFormatOpenCode, MCPFormatCodexTOML:
		return nil
	default:
		return fmt.Errorf("mcp.format %q must be one of %s, %s, %s, %s, %s",
			m.MCP.Format, MCPFormatStandard, MCPFormatClaude, MCPFormatCopilot,
			MCPFormatOpenCode, MCPFormatCodexTOML)
	}
}

func validateJSONOperation(operation HostJSONOperation) error {
	if operation.From != "" {
		if err := requireInsideRelative(operation.From, "host.json.from"); err != nil {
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
		return fmt.Errorf("host.json.when_credential cannot be used with when_auth = %q",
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
		for _, dotted := range sortedKeys(named.values) {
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

func validateEnvironmentSource(source HostEnvironmentSource) error {
	if err := config.ValidateBoxEnvironmentName(source.Name); err != nil {
		return fmt.Errorf("host.environment.name: %w", err)
	}
	if err := requireHomeRelative(source.From, "host.environment.from"); err != nil {
		return err
	}
	if err := requireDottedPath(source.Path, "host.environment.path"); err != nil {
		return err
	}
	if source.Pattern == "" {
		return fmt.Errorf("host.environment.pattern is required")
	}
	if _, err := regexp.Compile(source.Pattern); err != nil {
		return fmt.Errorf("host.environment.pattern %q is not a regular expression: %w", source.Pattern, err)
	}
	return nil
}

func (m *Manifest) EnvironmentAssignments() []string {
	return mapEnvironmentAssignments(m.Environment)
}

func (c Credential) EnvironmentAssignments() []string {
	return mapEnvironmentAssignments(c.Environment)
}

func mapEnvironmentAssignments(values map[string]any) []string {
	assignments := make([]string, 0, len(values))
	for _, name := range sortedKeys(values) {
		text, err := environmentValueText(values[name])
		if err != nil {
			continue
		}
		assignments = append(assignments, name+"="+text)
	}
	return assignments
}

func environmentValueText(value any) (string, error) {
	switch typed := value.(type) {
	case string:
		if strings.ContainsAny(typed, "\r\n") {
			return "", fmt.Errorf("must be a single line")
		}
		return typed, nil
	case bool:
		return strconv.FormatBool(typed), nil
	case int64:
		return strconv.FormatInt(typed, 10), nil
	case float64:
		return strconv.FormatFloat(typed, 'g', -1, 64), nil
	default:
		return "", fmt.Errorf("must be a string, number, or boolean")
	}
}

func requireLine(value, key string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s must be a non-empty string", key)
	}
	// ANSI escapes can rewrite the approval prompt.
	if strings.ContainsFunc(value, unicode.IsControl) {
		return fmt.Errorf(
			"%s must be a single line without control characters", key)
	}
	return nil
}

func requireInsideRelative(value, key string) error {
	if err := requireLine(value, key); err != nil {
		return err
	}
	if strings.HasPrefix(value, "/") {
		return fmt.Errorf("%s %q must be a relative path", key, value)
	}
	if hasClimbingSegment(value) {
		return fmt.Errorf("%s %q must not contain `..`", key, value)
	}
	return nil
}

func requireHomeRelative(value, key string) error {
	if err := requireLine(value, key); err != nil {
		return err
	}
	return requireInsideRelative(homeRelativePath(value), key)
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

func sortedKeys[Value any](values map[string]Value) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
