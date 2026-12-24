package broker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"prison/internal/broker/ca"
	"prison/internal/broker/control"
	"prison/internal/broker/protocol"
	"prison/internal/policy"
	"prison/internal/state"
	"prison/internal/vault"
)

const vaultLockedRefusal = "the vault is locked. Run `prison secret unlock`"

type vaultAuthorityStore struct {
	vault *vault.Vault
}

func (s vaultAuthorityStore) Authority(host string) (*ca.Authority, bool, error) {
	record, ok, err := s.vault.Authority(host)
	if err != nil || !ok || record == nil {
		return nil, ok, err
	}
	return &ca.Authority{
		KeyPEM:         record.KeyPEM,
		CertificatePEM: record.CertificatePEM,
		Created:        record.Created,
	}, true, nil
}

func (s vaultAuthorityStore) SetAuthority(host string, authority *ca.Authority) error {
	if authority == nil {
		return s.vault.SetAuthority(host, nil)
	}
	return s.vault.SetAuthority(host, &vault.Authority{
		KeyPEM:         authority.KeyPEM,
		CertificatePEM: authority.CertificatePEM,
		Created:        authority.Created,
	})
}

func (broker *Broker) logVaultReadError(what string, err error) {
	if !errors.Is(err, vault.ErrLocked) {
		broker.logger.Printf("cannot read vault %s: %v", what, err)
	}
}

func (broker *Broker) unlockVault(passphrase string) error {
	opened, err := vault.Open(broker.root.VaultFile(), passphrase)
	if err != nil {
		return err
	}
	broker.vaultMutex.Lock()
	previous := broker.vault
	broker.vault = opened
	broker.authorities = ca.New(vaultAuthorityStore{vault: opened}, broker.now)
	broker.vaultGeneration++
	if broker.oauth != nil {
		broker.oauth.clear(broker.vaultGeneration)
	}
	broker.vaultMutex.Unlock()
	if previous != nil {
		previous.Lock()
	}
	broker.notifyHostsChanged()
	return nil
}

func (broker *Broker) reloadVault() error {
	opened := broker.currentVault()
	if opened == nil {
		return nil
	}
	if err := opened.Reload(); err != nil {
		return err
	}
	broker.vaultMutex.Lock()
	if broker.vault == opened {
		broker.authorities = ca.New(vaultAuthorityStore{vault: opened}, broker.now)
		broker.vaultGeneration++
		if broker.oauth != nil {
			broker.oauth.clear(broker.vaultGeneration)
		}
	}
	broker.vaultMutex.Unlock()
	broker.notifyHostsChanged()
	return nil
}

func (broker *Broker) lockVault() {
	broker.vaultMutex.Lock()
	opened := broker.vault
	broker.vault = nil
	broker.authorities = nil
	broker.vaultGeneration++
	if broker.oauth != nil {
		broker.oauth.clear(broker.vaultGeneration)
	}
	broker.vaultMutex.Unlock()
	if opened != nil {
		opened.Lock()
	}
	broker.notifyHostsChanged()
}

func (broker *Broker) currentVault() *vault.Vault {
	broker.vaultMutex.Lock()
	defer broker.vaultMutex.Unlock()
	return broker.vault
}

func (broker *Broker) currentVaultWithGeneration() (*vault.Vault, uint64) {
	broker.vaultMutex.Lock()
	defer broker.vaultMutex.Unlock()
	return broker.vault, broker.vaultGeneration
}

func (broker *Broker) currentAuthorities() *ca.Authorities {
	broker.vaultMutex.Lock()
	defer broker.vaultMutex.Unlock()
	return broker.authorities
}

func (broker *Broker) vaultState() string {
	if broker.currentVault() != nil {
		return control.VaultUnlocked
	}
	if !vault.Exists(broker.root.VaultFile()) {
		return control.VaultAbsent
	}
	return control.VaultLocked
}

func isWrongPassphrase(err error) bool {
	return errors.Is(err, vault.ErrWrongPassphrase)
}

func (broker *Broker) grantedSecrets(snapshot *projectSnapshot) []*vault.Secret {
	opened := broker.currentVault()
	if opened == nil || len(snapshot.granted) == 0 {
		return nil
	}
	secrets, err := opened.Secrets()
	if err != nil {
		broker.logVaultReadError("secrets", err)
		return nil
	}
	var granted []*vault.Secret
	for _, secret := range secrets {
		if snapshot.granted[secret.Name] {
			granted = append(granted, secret)
		}
	}
	return granted
}

// grantedSecret returns nil for a locked vault and for an unknown name
// alike, so that a caller cannot tell the two apart.
func (broker *Broker) grantedSecret(snapshot *projectSnapshot, name string) *vault.Secret {
	if name == "" || !snapshot.granted[name] {
		return nil
	}
	opened := broker.currentVault()
	if opened == nil {
		return nil
	}
	secret, found, err := opened.Secret(name)
	if err != nil {
		broker.logVaultReadError("secret "+name, err)
		return nil
	}
	if !found {
		return nil
	}
	return secret
}

func (broker *Broker) interceptRoutes(snapshot *projectSnapshot) []*vault.Secret {
	var routes []*vault.Secret
	for _, secret := range broker.grantedSecrets(snapshot) {
		if secret.Mode == vault.ModeRoute && secret.Route != nil && secret.Route.Intercept {
			routes = append(routes, secret)
		}
	}
	return routes
}

func (broker *Broker) interceptRouteFor(snapshot *projectSnapshot, host string, port int) *vault.Secret {
	for _, secret := range broker.interceptRoutes(snapshot) {
		upstreamHost, upstreamPort := vault.SplitUpstream(secret.Route.Upstream)
		if upstreamHost == host && upstreamPort == port {
			return secret
		}
	}
	return nil
}

type inmateInterceptTarget struct {
	inmate   string
	host     string
	port     int
	wildcard bool
}

func (target inmateInterceptTarget) matches(host string, port int) bool {
	if target.port != port {
		return false
	}
	if target.wildcard {
		return host == target.host || strings.HasSuffix(host, "."+target.host)
	}
	return host == target.host
}

func (target inmateInterceptTarget) patternText() string {
	host := target.host
	if target.wildcard {
		host = "*." + host
	}
	return host + ":" + strconv.Itoa(target.port)
}

func parseInmateInterceptEntry(inmate, entry string) (inmateInterceptTarget, bool) {
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" {
		return inmateInterceptTarget{}, false
	}
	wildcard := false
	if strings.HasPrefix(trimmed, "*.") {
		wildcard = true
		trimmed = trimmed[2:]
	}
	host, port := vault.SplitUpstream(trimmed)
	if host == "" {
		return inmateInterceptTarget{}, false
	}
	return inmateInterceptTarget{
		inmate:   inmate,
		host:     host,
		port:     port,
		wildcard: wildcard,
	}, true
}

func (broker *Broker) inmateInterceptTargets(snapshot *projectSnapshot) []inmateInterceptTarget {
	if snapshot == nil || snapshot.profile == nil {
		return nil
	}
	var targets []inmateInterceptTarget
	for _, route := range snapshot.profile.Inmates {
		if snapshot.inmateProfiles[route.Name] == vault.InBoxInmateProfile {
			continue
		}
		if route.Intercept && route.Upstream != "" {
			if target, ok := parseInmateInterceptEntry(route.Name, route.Upstream); ok {
				targets = append(targets, target)
			}
		}
		for _, entry := range route.InterceptHosts {
			if target, ok := parseInmateInterceptEntry(route.Name, entry); ok {
				targets = append(targets, target)
			}
		}
	}
	return targets
}

type placeholderTokenTarget struct {
	inmate string
	host   string
	port   int
	path   string
}

func (broker *Broker) placeholderTokenTargets(snapshot *projectSnapshot) []placeholderTokenTarget {
	if snapshot == nil || snapshot.profile == nil {
		return nil
	}
	var targets []placeholderTokenTarget
	for _, route := range snapshot.profile.Inmates {
		if snapshot.inmateProfiles[route.Name] == vault.InBoxInmateProfile {
			continue
		}
		if route.PlaceholderTokenURL == "" {
			continue
		}
		parsed, err := url.Parse(route.PlaceholderTokenURL)
		if err != nil || parsed.Host == "" || parsed.Path == "" {
			continue
		}
		host, port := vault.SplitUpstream(parsed.Host)
		if host == "" {
			continue
		}
		targets = append(targets, placeholderTokenTarget{
			inmate: route.Name,
			host:   host,
			port:   port,
			path:   parsed.Path,
		})
	}
	return targets
}

func (broker *Broker) placeholderTokenInmateFor(snapshot *projectSnapshot,
	host string, port int) (inmate, tokenPath string, ok bool) {
	for _, target := range broker.placeholderTokenTargets(snapshot) {
		if target.host == host && target.port == port {
			return target.inmate, target.path, true
		}
	}
	return "", "", false
}

func (broker *Broker) interceptInmateFor(snapshot *projectSnapshot,
	host string, port int) (inmate, authorityHost string, ok bool) {
	for _, target := range broker.inmateInterceptTargets(snapshot) {
		if target.matches(host, port) {
			return target.inmate, target.host, true
		}
	}
	return "", "", false
}

func (broker *Broker) interceptHosts(snapshot *projectSnapshot) []string {
	seen := map[string]bool{}
	var hosts []string
	add := func(host string) {
		if host != "" && !seen[host] {
			seen[host] = true
			hosts = append(hosts, host)
		}
	}
	for _, secret := range broker.interceptRoutes(snapshot) {
		host, _ := vault.SplitUpstream(secret.Route.Upstream)
		add(host)
	}
	for _, target := range broker.inmateInterceptTargets(snapshot) {
		add(target.host)
	}
	for _, target := range broker.placeholderTokenTargets(snapshot) {
		add(target.host)
	}
	sort.Strings(hosts)
	return hosts
}

func (broker *Broker) interceptPatterns(snapshot *projectSnapshot) []policy.Pattern {
	var intercepts []policy.Pattern
	for _, secret := range broker.interceptRoutes(snapshot) {
		host, port := vault.SplitUpstream(secret.Route.Upstream)
		pattern, err := policy.ParsePattern(host + ":" + strconv.Itoa(port))
		if err == nil {
			intercepts = append(intercepts, pattern)
		}
	}
	for _, target := range broker.inmateInterceptTargets(snapshot) {
		pattern, err := policy.ParsePattern(target.patternText())
		if err == nil {
			intercepts = append(intercepts, pattern)
		}
	}
	for _, target := range broker.placeholderTokenTargets(snapshot) {
		pattern, err := policy.ParsePattern(target.host + ":" + strconv.Itoa(target.port))
		if err == nil {
			intercepts = append(intercepts, pattern)
		}
	}
	return intercepts
}

func (broker *Broker) allowListFor(snapshot *projectSnapshot) *policy.AllowList {
	return policy.NewAllowList(
		broker.floor.Load().patterns,
		snapshot.profileEgress,
		snapshot.egress,
		broker.tempEgress.patterns(snapshot.id),
		broker.interceptPatterns(snapshot),
	)
}

// environmentLines gives expose secrets priority over route secrets
// when two secrets set the same variable.
func (broker *Broker) environmentLines(snapshot *projectSnapshot) []string {
	assignments := map[string]string{}
	secrets := broker.grantedSecrets(snapshot)
	for _, secret := range secrets {
		if secret.Mode == vault.ModeRoute && secret.Route != nil &&
			secret.Route.BaseURLVariable != "" {
			assignments[secret.Route.BaseURLVariable] =
				"http://" + protocol.RouteHost(secret.Name)
		}
	}
	for _, secret := range secrets {
		if secret.Mode == vault.ModeRoute && secret.Route != nil &&
			secret.Route.TokenVariable != "" {
			assignments[secret.Route.TokenVariable] = secret.Route.TokenPlaceholder
		}
	}
	for _, secret := range secrets {
		if secret.Mode == vault.ModeExpose && secret.Expose != nil &&
			secret.Expose.Variable != "" {
			assignments[secret.Expose.Variable] = secret.Value
		}
	}
	names := make([]string, 0, len(assignments))
	for name := range assignments {
		names = append(names, name)
	}
	sort.Strings(names)
	lines := make([]string, 0, len(names))
	for _, name := range names {
		lines = append(lines, name+"="+assignments[name])
	}
	return lines
}

func upstreamAddress(upstream string) string {
	host, port := vault.SplitUpstream(upstream)
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func (broker *Broker) inmateCredentialSummaries() []control.InmateCredential {
	opened := broker.currentVault()
	if opened == nil {
		return nil
	}
	stored, err := opened.InmateCredentials()
	if err != nil {
		broker.logVaultReadError("inmate credentials", err)
		return nil
	}
	if len(stored) == 0 {
		return nil
	}
	summaries := make([]control.InmateCredential, 0, len(stored))
	for _, credential := range stored {
		summaries = append(summaries, control.InmateCredential{
			Inmate:   credential.Inmate,
			Profile:  credential.Profile,
			Variable: credential.Variable,
		})
	}
	return summaries
}

type resolvedInmateCredential struct {
	vault      *vault.Vault
	generation uint64
	profile    string
	spec       state.CredentialSpec
	credential *vault.InmateCredential
}

// resolveInmateCredential looks up the active profile and first populated
// credential matching specs. A named profile does not fall back to the default
// profile when missing.
func (broker *Broker) resolveInmateCredential(snapshot *projectSnapshot,
	inmate string, specs []state.CredentialSpec) (
	resolvedInmateCredential, string, bool,
) {
	profile := vault.DefaultInmateProfile
	overridden := false
	if snapshot != nil {
		if selected := snapshot.inmateProfiles[inmate]; selected != "" &&
			selected != vault.DefaultInmateProfile {
			if selected == vault.InBoxInmateProfile {
				return resolvedInmateCredential{},
					fmt.Sprintf("the %s inmate uses in-box login", inmate), false
			}
			profile = selected
			overridden = true
		}
	}
	opened, generation := broker.currentVaultWithGeneration()
	if opened == nil {
		if !vault.Exists(broker.root.VaultFile()) {
			return resolvedInmateCredential{}, fmt.Sprintf(
				"no credential for the %s inmate. Run `prison secret init`, "+
					"then `prison inmate auth set %s`", inmate, inmate), false
		}
		return resolvedInmateCredential{}, vaultLockedRefusal, false
	}
	for _, candidate := range specs {
		foundCredential, found, err := opened.InmateCredential(
			inmate, profile, candidate.Variable)
		if err != nil {
			if errors.Is(err, vault.ErrLocked) {
				return resolvedInmateCredential{}, vaultLockedRefusal, false
			}
			return resolvedInmateCredential{},
				fmt.Sprintf("cannot read the vault: %v", err), false
		}
		if found && foundCredential.Value != "" {
			return resolvedInmateCredential{
				vault:      opened,
				generation: generation,
				profile:    profile,
				spec:       candidate,
				credential: foundCredential,
			}, "", true
		}
	}
	if overridden {
		return resolvedInmateCredential{}, fmt.Sprintf(
			"no credential for the %s inmate in profile %q. "+
				"Run `prison inmate auth set %s --profile %s`",
			inmate, profile, inmate, profile), false
	}
	return resolvedInmateCredential{}, fmt.Sprintf(
		"no credential for the %s inmate. Run `prison inmate auth set %s`",
		inmate, inmate), false
}

func (broker *Broker) hasInmateCredential(snapshot *projectSnapshot,
	inmate string, specs []state.CredentialSpec) (refusal string, ok bool) {
	_, refusal, ok = broker.resolveInmateCredential(snapshot, inmate, specs)
	return refusal, ok
}

func (broker *Broker) oauthRefusal(action, inmate string, err error) string {
	if errors.Is(err, errVaultChanged) && broker.currentVault() == nil {
		return vaultLockedRefusal
	}
	return fmt.Sprintf("cannot %s for the %s inmate: %v", action, inmate, err)
}

func (broker *Broker) chooseInmateCredential(ctx context.Context,
	snapshot *projectSnapshot, inmate string,
	specs []state.CredentialSpec) (header, value, refusal string, ok bool) {
	resolved, refusal, ok := broker.resolveInmateCredential(
		snapshot, inmate, specs)
	if !ok {
		return "", "", refusal, false
	}
	header = resolved.spec.Header
	if header == "" {
		header = "Authorization"
	}
	secretValue := resolved.credential.Value
	tokenURL := resolved.spec.TokenURL
	clientID := resolved.spec.ClientID
	clientSecret := ""
	if resolved.credential.OAuth != nil {
		if resolved.credential.OAuth.TokenURL != "" {
			tokenURL = resolved.credential.OAuth.TokenURL
		}
		if resolved.credential.OAuth.ClientID != "" {
			clientID = resolved.credential.OAuth.ClientID
		}
		clientSecret = resolved.credential.OAuth.ClientSecret
	}
	if tokenURL != "" {
		refreshed, rotated, err := broker.oauth.accessToken(
			ctx, resolved.generation, oauthRequest{
				inmate:       inmate,
				profile:      resolved.profile,
				variable:     resolved.spec.Variable,
				tokenURL:     tokenURL,
				clientID:     clientID,
				clientSecret: clientSecret,
				refreshToken: resolved.credential.Value,
			})
		if err != nil {
			return "", "", broker.oauthRefusal(
				"refresh OAuth token", inmate, err), false
		}
		if rotated != "" {
			resolved.credential.Value = rotated
			if _, err := resolved.vault.PutInmateCredential(
				resolved.credential); err != nil {
				broker.logger.Printf(
					"inmate %s: cannot save rotated refresh token: %v",
					inmate, err)
			}
		}
		secretValue = refreshed
	} else if resolved.spec.ExchangeURL != "" {
		exchanged, err := broker.oauth.exchangeBearerToken(
			ctx, resolved.generation, exchangeRequest{
				inmate:      inmate,
				profile:     resolved.profile,
				variable:    resolved.spec.Variable,
				exchangeURL: resolved.spec.ExchangeURL,
				credential:  resolved.credential.Value,
			})
		if err != nil {
			return "", "", broker.oauthRefusal(
				"exchange credential", inmate, err), false
		}
		secretValue = exchanged
	}
	return header, resolved.spec.Prefix + secretValue, "", true
}
