package cli

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"prison/internal/broker/brokerlog"
	"prison/internal/vault"
)

func entriesNamingASecret(entries []brokerlog.Entry) []brokerlog.Entry {
	kept := make([]brokerlog.Entry, 0, len(entries))
	for _, entry := range entries {
		if entry.Secret != "" {
			kept = append(kept, entry)
		}
	}
	return kept
}

func describeSecretLogEntry(entry brokerlog.Entry) string {
	if entry.Path != "" {
		method := entry.Method
		if method == "" {
			method = "?"
		}
		return method + " " + entry.Path
	}
	if entry.Host != "" {
		outcome := entry.Outcome
		if outcome == "" {
			outcome = entry.Kind
		}
		return fmt.Sprintf("%s %s:%d", outcome, entry.Host, entry.Port)
	}
	if entry.Outcome != "" {
		return entry.Outcome
	}
	return entry.Kind
}

func formatSecretLogTime(moment time.Time) string {
	if moment.IsZero() {
		return ""
	}
	return moment.Format(secretLogTimeLayout)
}

func formatSecretLogStatus(status int) string {
	if status == 0 {
		return ""
	}
	return strconv.Itoa(status)
}

func describeGrantingProjects(granting []string) string {
	if len(granting) == 0 {
		return "no project"
	}
	return strings.Join(granting, ", ")
}

func describeSecret(secret *vault.Secret) string {
	switch {
	case secret.Route != nil:
		return secret.Route.Upstream + secret.Route.PathPrefix
	case secret.Sign != nil:
		if secret.Sign.Algorithm == vault.AlgorithmSSHAgent {
			fingerprint := secret.Sign.Fingerprint
			if fingerprint == "" {
				fingerprint = "any key"
			}
			return "ssh agent, " + fingerprint
		}
		return secret.Sign.Algorithm
	case secret.Expose != nil:
		return secret.Expose.Variable
	}
	return secret.Mode
}

func describeSecretRecord(secret *vault.Secret) string {
	lines := []string{
		secretLine("name", "%s", secret.Name),
		secretLine("mode", "%s", secret.Mode),
	}
	if secret.Description != "" {
		lines = append(lines,
			secretLine("description", "%s", secret.Description))
	}
	lines = append(lines,
		secretLine("value", "%s", vault.Digest(secret.Value)),
		secretLine("created", "%s", formatSecretCreated(secret.Created)))
	switch {
	case secret.Route != nil:
		lines = append(lines, describeRouteLines(secret.Route)...)
	case secret.Sign != nil:
		lines = append(lines, describeSignLines(secret.Sign)...)
	case secret.Expose != nil:
		lines = append(lines,
			secretLine("variable", "%s", secret.Expose.Variable))
	}
	return strings.Join(lines, "\n")
}

func describeRouteLines(route *vault.RouteSpec) []string {
	methods := "any"
	if len(route.Methods) > 0 {
		methods = strings.Join(route.Methods, ", ")
	}
	rateLimit := "none"
	if route.RateLimit > 0 {
		rateLimit = strconv.Itoa(route.RateLimit)
	}
	baseURL := route.BaseURLVariable
	if baseURL == "" {
		baseURL = "-"
	}
	tokenVar := route.TokenVariable
	if tokenVar == "" {
		tokenVar = "-"
	}
	tokenPlaceholder := route.TokenPlaceholder
	if tokenPlaceholder == "" {
		tokenPlaceholder = "-"
	}
	intercept := "no"
	if route.Intercept {
		intercept = "yes, terminates TLS for this host"
	}
	return []string{
		secretLine("upstream", "%s", route.Upstream),
		secretLine("path prefix", "%s", route.PathPrefix),
		secretLine("header", "%s: %s<value>", route.Header, route.Prefix),
		secretLine("base url", "%s", baseURL),
		secretLine("token var", "%s", tokenVar),
		secretLine("token placeholder", "%s", tokenPlaceholder),
		secretLine("methods", "%s", methods),
		secretLine("rate limit", "%s", rateLimit),
		secretLine("intercept", "%s", intercept),
	}
}

func describeSignLines(sign *vault.SignSpec) []string {
	lines := []string{secretLine("algorithm", "%s", sign.Algorithm)}
	if sign.Fingerprint != "" {
		lines = append(lines,
			secretLine("fingerprint", "%s", sign.Fingerprint))
	}
	namespace := sign.Namespace
	if namespace == "" {
		namespace = "-"
	}
	return append(lines, secretLine("namespace", "%s", namespace))
}

func formatSecretCreated(moment time.Time) string {
	if moment.IsZero() {
		return "unknown"
	}
	return moment.Format(time.RFC3339)
}

func secretLine(label, format string, arguments ...any) string {
	return fmt.Sprintf("%-*s %s", secretLabelWidth, label,
		fmt.Sprintf(format, arguments...))
}

func printSecretsAsJSON(secrets []*vault.Secret) error {
	records := make(map[string]*vault.Secret, len(secrets))
	for _, secret := range secrets {
		records[secret.Name] = secretWithDigestedValue(secret)
	}
	return printSecretJSON(records)
}

func secretWithDigestedValue(secret *vault.Secret) *vault.Secret {
	copied := *secret
	copied.Value = vault.Digest(secret.Value)
	return &copied
}

func printSecretJSON(value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("cannot encode JSON: %w", err)
	}
	fmt.Println(string(encoded))
	return nil
}
