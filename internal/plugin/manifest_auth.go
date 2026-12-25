package plugin

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"prison/internal/config"
	"prison/internal/policy"
)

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

// InBoxAuthTable defines configuration used for in-box login.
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

func (c Credential) EnvironmentAssignments() []string {
	return mapEnvironmentAssignments(c.Environment)
}

func (m *Manifest) validateAuth() error {
	if m.Auth == nil {
		return nil
	}
	if err := m.validateAuthUpstream(); err != nil {
		return err
	}
	if err := m.validateInterceptHosts(); err != nil {
		return err
	}
	if m.Auth.PlaceholderTokenURL != "" {
		err := validateHTTPSURL(
			m.Auth.PlaceholderTokenURL, "auth.placeholder_token_url", true)
		if err != nil {
			return err
		}
	}
	if !strings.HasPrefix(m.Auth.PathPrefix, "/") {
		return fmt.Errorf(
			"auth.path_prefix %q must start with `/`", m.Auth.PathPrefix)
	}
	if err := requireLine(m.Auth.PathPrefix, "auth.path_prefix"); err != nil {
		return err
	}
	if err := m.validateAuthEnvironmentVariables(); err != nil {
		return err
	}
	if len(m.Auth.Credentials) == 0 {
		return fmt.Errorf(
			"[[auth.credentials]] must have at least one entry")
	}
	for _, credential := range m.Auth.Credentials {
		if err := validateAuthCredential(credential); err != nil {
			return err
		}
	}
	return m.validateInBoxHosts()
}

func (m *Manifest) validateAuthUpstream() error {
	if m.Auth.Upstream == "" && len(m.Auth.InterceptHosts) == 0 {
		return fmt.Errorf("auth.upstream or auth.intercept_hosts is required")
	}
	if m.Auth.Upstream == "" {
		return nil
	}
	if err := requireLine(m.Auth.Upstream, "auth.upstream"); err != nil {
		return err
	}
	pattern, err := policy.ParsePattern(m.Auth.Upstream)
	if err != nil || pattern.Wildcard || pattern.AllPorts || pattern.IsIP() ||
		pattern.EffectiveProtocol() != policy.ProtocolTCP {
		return fmt.Errorf(
			"auth.upstream %q must be host or host:port", m.Auth.Upstream)
	}
	return nil
}

func (m *Manifest) validateInterceptHosts() error {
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
		if pattern.IsIP() || pattern.EffectiveProtocol() != policy.ProtocolTCP {
			return fmt.Errorf(
				"auth.intercept_hosts %q must be a TCP host name", host)
		}
		if pattern.Wildcard && !strings.Contains(pattern.Host, ".") {
			return fmt.Errorf(
				"auth.intercept_hosts %q wildcard domain is too broad", host)
		}
	}
	return nil
}

func (m *Manifest) validateAuthEnvironmentVariables() error {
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
		if err := validateOptionalEnvVar(named.value, named.key, false); err != nil {
			return err
		}
	}
	return nil
}

func validateAuthCredential(credential Credential) error {
	err := validateOptionalEnvVar(
		credential.Variable, "auth.credentials.variable", false)
	if err != nil {
		return err
	}
	if err := requireLine(
		credential.Header, "auth.credentials.header"); err != nil {
		return err
	}
	if strings.ContainsAny(credential.Prefix, "\r\n") {
		return fmt.Errorf("auth.credentials.prefix must be a single line")
	}
	if credential.TokenURL != "" {
		err := validateHTTPSURL(
			credential.TokenURL, "auth.credentials.token_url", false)
		if err != nil {
			return err
		}
	}
	if credential.ClientID != "" {
		if credential.TokenURL == "" {
			return fmt.Errorf(
				"auth.credentials.client_id needs auth.credentials.token_url")
		}
		if err := requireLine(
			credential.ClientID, "auth.credentials.client_id"); err != nil {
			return err
		}
	}
	if credential.ExchangeURL != "" {
		if credential.TokenURL != "" {
			return fmt.Errorf(
				"auth.credentials.exchange_url cannot be combined " +
					"with auth.credentials.token_url")
		}
		err := validateHTTPSURL(
			credential.ExchangeURL, "auth.credentials.exchange_url", false)
		if err != nil {
			return err
		}
	}
	for _, named := range []struct {
		value, key string
	}{
		{credential.BaseURLVariable, "auth.credentials.base_url_variable"},
		{credential.TokenVariable, "auth.credentials.token_variable"},
	} {
		if err := validateOptionalEnvVar(named.value, named.key, true); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(credential.Environment)) {
		if err := config.ValidateBoxEnvironmentName(name); err != nil {
			return fmt.Errorf("auth.credentials.environment: %w", err)
		}
		if _, err := config.FormatEnvironmentValue(
			"auth.credentials.environment."+name,
			credential.Environment[name]); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manifest) validateInBoxHosts() error {
	if m.Auth.InBox == nil {
		return nil
	}
	for _, host := range m.Auth.InBox.Hosts {
		if err := requireLine(host, "auth.in_box.hosts"); err != nil {
			return err
		}
		if _, err := policy.ParsePattern(host); err != nil {
			return fmt.Errorf("auth.in_box.hosts: %w", err)
		}
	}
	return nil
}

func validateHTTPSURL(raw, key string, requirePath bool) error {
	if err := requireLine(raw, key); err != nil {
		return err
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		if requirePath {
			return fmt.Errorf(
				"%s %q must be an https:// URL with a path", key, raw)
		}
		return fmt.Errorf("%s %q must be an https:// URL", key, raw)
	}
	if requirePath && parsed.Path == "" {
		return fmt.Errorf(
			"%s %q must be an https:// URL with a path", key, raw)
	}
	return nil
}

func validateOptionalEnvVar(value, key string, allowEmpty bool) error {
	if value == "" && allowEmpty {
		return nil
	}
	if err := requireLine(value, key); err != nil {
		return err
	}
	if err := config.ValidateEnvironmentName(value); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return nil
}
