package vault

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"prison/internal/policy"
)

// Secret names are DNS labels under `prison.internal`, so the alphabet
// is narrow.
var (
	secretNamePattern          = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	environmentVariablePattern = regexp.MustCompile(
		`^[A-Za-z_][A-Za-z0-9_]*$`)
	fingerprintPattern = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}=?$`)
	httpMethodPattern  = regexp.MustCompile(`^[A-Z]+$`)
)

const digestPreviewLength = 12

const defaultUpstreamPort = 443

// ValidateSecret also normalizes the fields that have a canonical form.
func ValidateSecret(secret *Secret) error {
	if secret == nil {
		return errors.New("no secret record given")
	}
	if !secretNamePattern.MatchString(secret.Name) {
		return fmt.Errorf(
			"%q is not a valid secret name. Use up to 32 lowercase letters, "+
				"digits, and hyphens, starting with a letter", secret.Name)
	}
	if secret.Name == ReservedSecretName {
		return fmt.Errorf(
			"%q is reserved for the broker", secret.Name)
	}
	if err := validateModeSpecs(secret); err != nil {
		return err
	}
	switch secret.Mode {
	case ModeRoute:
		return validateRoute(secret)
	case ModeSign:
		return validateSign(secret)
	default:
		return validateExpose(secret)
	}
}

func validateModeSpecs(secret *Secret) error {
	switch secret.Mode {
	case ModeRoute, ModeSign, ModeExpose:
	default:
		return fmt.Errorf(
			"%q is not a secret mode. Use `route`, `sign`, or `expose`",
			secret.Mode)
	}
	present := map[string]bool{
		ModeRoute:  secret.Route != nil,
		ModeSign:   secret.Sign != nil,
		ModeExpose: secret.Expose != nil,
	}
	if !present[secret.Mode] {
		return fmt.Errorf(
			"a %s secret needs its %s configuration", secret.Mode, secret.Mode)
	}
	for mode, set := range present {
		if set && mode != secret.Mode {
			return fmt.Errorf(
				"a %s secret cannot have %s configuration", secret.Mode, mode)
		}
	}
	return nil
}

func validateRoute(secret *Secret) error {
	route := secret.Route
	if route.Upstream == "" {
		return errors.New("a route secret needs an upstream")
	}
	host, port, err := parseUpstream(route.Upstream)
	if err != nil {
		return err
	}
	if route.Intercept {
		if _, isIP := policy.ParseHostAddr(host); isIP {
			return fmt.Errorf(
				"intercept upstream %q must be a hostname", route.Upstream)
		}
	}
	route.Upstream = formatUpstream(host, port)
	if !strings.HasPrefix(route.PathPrefix, "/") {
		return fmt.Errorf(
			"the path prefix %q must start with \"/\"", route.PathPrefix)
	}
	if !isValidHTTPHeaderName(route.Header) {
		return fmt.Errorf(
			"%q is not a valid header name", route.Header)
	}
	if strings.ContainsAny(route.Prefix, "\r\n") {
		return errors.New("a header prefix cannot contain a newline")
	}
	if route.BaseURLVariable != "" &&
		!environmentVariablePattern.MatchString(route.BaseURLVariable) {
		return fmt.Errorf(
			"%q is not an environment variable name", route.BaseURLVariable)
	}
	if route.TokenVariable != "" &&
		!environmentVariablePattern.MatchString(route.TokenVariable) {
		return fmt.Errorf(
			"%q is not an environment variable name", route.TokenVariable)
	}
	if route.TokenVariable != "" && route.TokenPlaceholder == "" {
		return errors.New("a token variable needs a token placeholder")
	}
	if route.TokenPlaceholder != "" && route.TokenVariable == "" {
		return errors.New("a token placeholder needs a token variable")
	}
	if route.TokenPlaceholder != "" &&
		strings.ContainsAny(route.TokenPlaceholder, "\r\n") {
		return errors.New("a token placeholder cannot contain a newline")
	}
	methods, err := normalizeMethods(route.Methods)
	if err != nil {
		return err
	}
	route.Methods = methods
	if route.RateLimit < 0 {
		return errors.New("a rate limit cannot be negative")
	}
	if secret.Value == "" {
		return errors.New("a route secret needs a value")
	}
	if strings.ContainsAny(secret.Value, "\r\n") {
		return errors.New("a route secret cannot contain a newline")
	}
	return nil
}

func validateSign(secret *Secret) error {
	sign := secret.Sign
	switch sign.Algorithm {
	case AlgorithmSSHAgent:
		if !fingerprintPattern.MatchString(sign.Fingerprint) {
			return errors.New("an ssh-agent secret needs a `SHA256:` " +
				"fingerprint. Run `ssh-add -l` to list them")
		}
		if secret.Value != "" {
			return errors.New("an ssh-agent secret cannot have a value")
		}
	case AlgorithmHMACSHA256:
		if secret.Value == "" {
			return errors.New("an hmac-sha256 secret needs a value")
		}
	default:
		return fmt.Errorf(
			"%q is not a signing algorithm. Use %s or %s",
			sign.Algorithm, AlgorithmSSHAgent, AlgorithmHMACSHA256)
	}
	if sign.RateLimit < 0 {
		return errors.New("a rate limit cannot be negative")
	}
	return nil
}

func validateExpose(secret *Secret) error {
	if !environmentVariablePattern.MatchString(secret.Expose.Variable) {
		return fmt.Errorf(
			"%q is not an environment variable name", secret.Expose.Variable)
	}
	if secret.Value == "" {
		return errors.New("an exposed secret needs a value")
	}
	if strings.ContainsAny(secret.Value, "\r\n") {
		return errors.New("an exposed secret cannot contain a newline. " +
			"Use sign mode for a multi-line key")
	}
	return nil
}

func ValidateInmateProfile(profile string) error {
	if !secretNamePattern.MatchString(profile) {
		return fmt.Errorf(
			"%q is not a valid profile name. Use up to 32 lowercase letters, "+
				"digits, and hyphens, starting with a letter", profile)
	}
	if profile == InBoxInmateProfile {
		return fmt.Errorf("%q is reserved for in-box login", profile)
	}
	return nil
}

// ValidateInmateCredential sets an empty Profile to DefaultInmateProfile.
func ValidateInmateCredential(credential *InmateCredential) error {
	if credential == nil {
		return errors.New("no inmate credential given")
	}
	if !secretNamePattern.MatchString(credential.Inmate) {
		return fmt.Errorf(
			"%q is not a valid inmate name. Use up to 32 lowercase letters, "+
				"digits, and hyphens, starting with a letter", credential.Inmate)
	}
	if credential.Profile == "" {
		credential.Profile = DefaultInmateProfile
	}
	if err := ValidateInmateProfile(credential.Profile); err != nil {
		return err
	}
	if !environmentVariablePattern.MatchString(credential.Variable) {
		return fmt.Errorf(
			"%q is not an environment variable name", credential.Variable)
	}
	if credential.Value == "" {
		return errors.New("an inmate credential needs a value")
	}
	if strings.ContainsAny(credential.Value, "\r\n") {
		return errors.New("an inmate credential cannot contain a newline")
	}
	if credential.OAuth != nil {
		if err := ValidateOAuthTokenURL(credential.OAuth.TokenURL); err != nil {
			return err
		}
		if strings.ContainsAny(credential.OAuth.ClientID, "\r\n") {
			return errors.New("an OAuth client ID cannot contain a newline")
		}
		if strings.ContainsAny(credential.OAuth.ClientSecret, "\r\n") {
			return errors.New("an OAuth client secret cannot contain a newline")
		}
	}
	return nil
}

func ValidateOAuthTokenURL(raw string) error {
	if raw == "" {
		return nil
	}
	if strings.ContainsAny(raw, "\r\n \t") {
		return fmt.Errorf("token URL %q is not valid", raw)
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
		return fmt.Errorf("token URL %q must be an https:// URL", raw)
	}
	return nil
}

func InmateCredentialKey(inmate, profile, variable string) string {
	if profile == "" {
		profile = DefaultInmateProfile
	}
	return inmate + "/" + profile + "/" + variable
}

// normalizeMethods returns nil for an empty list, which allows all
// methods.
func normalizeMethods(methods []string) ([]string, error) {
	seen := map[string]bool{}
	for _, method := range methods {
		method = strings.ToUpper(strings.TrimSpace(method))
		if method == "" {
			continue
		}
		if !httpMethodPattern.MatchString(method) {
			return nil, fmt.Errorf("%q is not an HTTP method", method)
		}
		seen[method] = true
	}
	if len(seen) == 0 {
		return nil, nil
	}
	normalized := make([]string, 0, len(seen))
	for method := range seen {
		normalized = append(normalized, method)
	}
	sort.Strings(normalized)
	return normalized, nil
}

func Digest(value string) string {
	if value == "" {
		return "-"
	}
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(sum[:])[:digestPreviewLength]
}

func SplitUpstream(upstream string) (host string, port int) {
	host, port, err := parseUpstream(upstream)
	if err != nil {
		return policy.NormalizeHost(upstream), defaultUpstreamPort
	}
	return host, port
}

func parseUpstream(upstream string) (host string, port int, err error) {
	trimmed := strings.TrimSpace(upstream)
	if trimmed == "" {
		return "", 0, errors.New("an upstream cannot be empty")
	}
	if strings.Contains(trimmed, "://") {
		return "", 0, fmt.Errorf(
			"upstream %q must not have a scheme", upstream)
	}
	if strings.ContainsAny(trimmed, "/@ \t\r\n") {
		return "", 0, fmt.Errorf(
			"upstream %q is not valid. Use host or host:port", upstream)
	}
	host, port, ok := policy.SplitHostPort(trimmed, defaultUpstreamPort)
	if !ok {
		return "", 0, fmt.Errorf(
			"upstream %q is not a valid host or host:port", upstream)
	}
	return host, port, nil
}

func isValidHTTPHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for index := range len(name) {
		ch := name[index]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') {
			continue
		}
		switch ch {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func formatUpstream(host string, port int) string {
	return policy.FormatHostPort(host, port, defaultUpstreamPort)
}
