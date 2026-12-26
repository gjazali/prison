package broker

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	"prison/internal/broker/ca"
	"prison/internal/broker/control"
	"prison/internal/broker/protocol"
	"prison/internal/broker/relay"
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

func (s vaultAuthorityStore) SetAuthority(
	host string, authority *ca.Authority,
) error {
	if authority == nil {
		return s.vault.SetAuthority(host, nil)
	}
	return s.vault.SetAuthority(host, &vault.Authority{
		KeyPEM:         authority.KeyPEM,
		CertificatePEM: authority.CertificatePEM,
		Created:        authority.Created,
	})
}

type routeInterceptTarget struct {
	secretName string
	host       string
	port       int
	pattern    policy.Pattern
	hasPattern bool
}

type vaultStore struct {
	vaultPath string
	now       func() time.Time
	logger    *log.Logger
	onChange  func()

	mutex           sync.Mutex
	vault           *vault.Vault
	authorities     *ca.Authorities
	generation      uint64
	routeIntercepts []routeInterceptTarget

	oauth *oauthCache
}

func newVaultStore(
	vaultPath string,
	tlsConfig *tls.Config,
	dialContext relay.DialContextFunc,
	now func() time.Time,
	logger *log.Logger,
	onChange func(),
) *vaultStore {
	return &vaultStore{
		vaultPath: vaultPath,
		now:       now,
		logger:    logger,
		onChange:  onChange,
		oauth:     newOAuthCache(tlsConfig, dialContext, now),
	}
}

func compileRouteIntercepts(
	opened *vault.Vault,
) ([]routeInterceptTarget, error) {
	secrets, err := opened.Secrets()
	if err != nil {
		return nil, err
	}
	var routes []routeInterceptTarget
	for _, secret := range secrets {
		if secret.Mode != vault.ModeRoute || secret.Route == nil ||
			!secret.Route.Intercept {
			continue
		}
		host, port := vault.SplitUpstream(secret.Route.Upstream)
		pattern, parseErr := policy.ParsePattern(
			net.JoinHostPort(host, strconv.Itoa(port)))
		routes = append(routes, routeInterceptTarget{
			secretName: secret.Name,
			host:       host,
			port:       port,
			pattern:    pattern,
			hasPattern: parseErr == nil,
		})
	}
	return routes, nil
}

func (store *vaultStore) logReadError(what string, err error) {
	if !errors.Is(err, vault.ErrLocked) && store.logger != nil {
		store.logger.Printf("cannot read vault %s: %v", what, err)
	}
}

func (store *vaultStore) notifyChanged() {
	if store.onChange != nil {
		store.onChange()
	}
}

func (store *vaultStore) exists() bool {
	return vault.Exists(store.vaultPath)
}

func (store *vaultStore) unlock(passphrase string) error {
	opened, err := vault.Open(store.vaultPath, passphrase)
	if err != nil {
		return err
	}
	routes, err := compileRouteIntercepts(opened)
	if err != nil {
		opened.Lock()
		return err
	}
	store.mutex.Lock()
	previous := store.vault
	store.vault = opened
	store.authorities = ca.New(vaultAuthorityStore{vault: opened}, store.now)
	store.routeIntercepts = routes
	store.generation++
	store.oauth.clear(store.generation)
	store.mutex.Unlock()
	if previous != nil {
		previous.Lock()
	}
	store.notifyChanged()
	return nil
}

func (store *vaultStore) reload() error {
	opened := store.currentVault()
	if opened == nil {
		return nil
	}
	if err := opened.Reload(); err != nil {
		return err
	}
	routes, err := compileRouteIntercepts(opened)
	if err != nil {
		return err
	}
	store.mutex.Lock()
	changed := store.vault == opened
	if changed {
		authorityStore := vaultAuthorityStore{vault: opened}
		store.authorities = ca.New(authorityStore, store.now)
		store.routeIntercepts = routes
		store.generation++
		store.oauth.clear(store.generation)
	}
	store.mutex.Unlock()
	if changed {
		store.notifyChanged()
	}
	return nil
}

func (store *vaultStore) lock() {
	store.mutex.Lock()
	opened := store.vault
	store.vault = nil
	store.authorities = nil
	store.routeIntercepts = nil
	store.generation++
	store.oauth.clear(store.generation)
	store.mutex.Unlock()
	if opened != nil {
		opened.Lock()
	}
	store.notifyChanged()
}

func (store *vaultStore) currentVault() *vault.Vault {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	return store.vault
}

func (store *vaultStore) currentVaultWithGeneration() (*vault.Vault, uint64) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	return store.vault, store.generation
}

func (store *vaultStore) currentAuthorities() *ca.Authorities {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	return store.authorities
}

func (store *vaultStore) currentRouteIntercepts() []routeInterceptTarget {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	return store.routeIntercepts
}

func (store *vaultStore) state() string {
	if store.currentVault() != nil {
		return control.VaultUnlocked
	}
	if !store.exists() {
		return control.VaultAbsent
	}
	return control.VaultLocked
}

func isWrongPassphrase(err error) bool {
	return errors.Is(err, vault.ErrWrongPassphrase)
}

func (store *vaultStore) grantedSecrets(
	snapshot *projectSnapshot,
) []*vault.Secret {
	opened := store.currentVault()
	if opened == nil || snapshot == nil || len(snapshot.granted) == 0 {
		return nil
	}
	secrets, err := opened.Secrets()
	if err != nil {
		store.logReadError("secrets", err)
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
func (store *vaultStore) grantedSecret(
	snapshot *projectSnapshot, name string,
) *vault.Secret {
	if name == "" || snapshot == nil || !snapshot.granted[name] {
		return nil
	}
	opened := store.currentVault()
	if opened == nil {
		return nil
	}
	secret, found, err := opened.Secret(name)
	if err != nil {
		store.logReadError("secret "+name, err)
		return nil
	}
	if !found {
		return nil
	}
	return secret
}

func (store *vaultStore) interceptRouteFor(
	snapshot *projectSnapshot, host string, port int,
) (string, bool) {
	if snapshot == nil || len(snapshot.granted) == 0 {
		return "", false
	}
	for _, target := range store.currentRouteIntercepts() {
		if snapshot.granted[target.secretName] &&
			target.host == host && target.port == port {
			return target.secretName, true
		}
	}
	return "", false
}

func (store *vaultStore) routeInterceptHosts(
	snapshot *projectSnapshot,
) []string {
	if snapshot == nil || len(snapshot.granted) == 0 {
		return nil
	}
	routes := store.currentRouteIntercepts()
	if len(routes) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var hosts []string
	for _, target := range routes {
		if !snapshot.granted[target.secretName] ||
			target.host == "" || seen[target.host] {
			continue
		}
		seen[target.host] = true
		hosts = append(hosts, target.host)
	}
	sort.Strings(hosts)
	return hosts
}

func (store *vaultStore) routeInterceptPatterns(
	snapshot *projectSnapshot,
) []policy.Pattern {
	if snapshot == nil || len(snapshot.granted) == 0 {
		return nil
	}
	routes := store.currentRouteIntercepts()
	if len(routes) == 0 {
		return nil
	}
	var patterns []policy.Pattern
	for _, target := range routes {
		if snapshot.granted[target.secretName] && target.hasPattern {
			patterns = append(patterns, target.pattern)
		}
	}
	return patterns
}

// environmentLines gives expose secrets priority over route secrets
// when two secrets set the same variable.
func (store *vaultStore) environmentLines(
	snapshot *projectSnapshot,
) []string {
	assignments := map[string]string{}
	secrets := store.grantedSecrets(snapshot)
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

func (store *vaultStore) inmateCredentialSummaries() []control.InmateCredential {
	opened := store.currentVault()
	if opened == nil {
		return nil
	}
	stored, err := opened.InmateCredentials()
	if err != nil {
		store.logReadError("inmate credentials", err)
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
func (store *vaultStore) resolveInmateCredential(
	snapshot *projectSnapshot, inmate string, specs []state.CredentialSpec,
) (resolvedInmateCredential, string, bool) {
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
	opened, generation := store.currentVaultWithGeneration()
	if opened == nil {
		if !store.exists() {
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

func (store *vaultStore) hasInmateCredential(
	snapshot *projectSnapshot, inmate string, specs []state.CredentialSpec,
) (refusal string, ok bool) {
	_, refusal, ok = store.resolveInmateCredential(snapshot, inmate, specs)
	return refusal, ok
}

func (store *vaultStore) oauthRefusal(action, inmate string, err error) string {
	if errors.Is(err, errVaultChanged) && store.currentVault() == nil {
		return vaultLockedRefusal
	}
	return fmt.Sprintf("cannot %s for the %s inmate: %v", action, inmate, err)
}

func (store *vaultStore) chooseInmateCredential(
	ctx context.Context,
	snapshot *projectSnapshot,
	inmate string,
	specs []state.CredentialSpec,
) (header, value, refusal string, ok bool) {
	resolved, refusal, ok := store.resolveInmateCredential(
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
		refreshed, rotated, err := store.oauth.accessToken(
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
			return "", "", store.oauthRefusal(
				"refresh OAuth token", inmate, err), false
		}
		if rotated != "" {
			resolved.credential.Value = rotated
			if _, err := resolved.vault.PutInmateCredential(
				resolved.credential); err != nil && store.logger != nil {
				store.logger.Printf(
					"inmate %s: cannot save rotated refresh token: %v",
					inmate, err)
			}
		}
		secretValue = refreshed
	} else if resolved.spec.ExchangeURL != "" {
		exchanged, err := store.oauth.exchangeBearerToken(
			ctx, resolved.generation, exchangeRequest{
				inmate:      inmate,
				profile:     resolved.profile,
				variable:    resolved.spec.Variable,
				exchangeURL: resolved.spec.ExchangeURL,
				credential:  resolved.credential.Value,
			})
		if err != nil {
			return "", "", store.oauthRefusal(
				"exchange credential", inmate, err), false
		}
		secretValue = exchanged
	}
	return header, resolved.spec.Prefix + secretValue, "", true
}
