package broker

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"prison/internal/broker/relay"
	"prison/internal/vault"
)

const (
	oauthRefreshTimeout     = 15 * time.Second
	oauthRefreshMargin      = 60 * time.Second
	oauthDefaultLifetime    = 5 * time.Minute
	oauthMaxResponseBytes   = 1 << 20
	oauthPruneThreshold     = 64
	oauthMaxLifetimeSeconds = int64(math.MaxInt64 / time.Second)
)

type oauthRequest struct {
	inmate       string
	profile      string
	variable     string
	tokenURL     string
	clientID     string
	clientSecret string
	refreshToken string
}

type oauthEntry struct {
	mutex       sync.Mutex
	active      int
	accessToken string
	expiresAt   time.Time
}

var errVaultChanged = errors.New("the vault changed")

type oauthCache struct {
	client         *http.Client
	now            func() time.Time
	pruneThreshold int
	mutex          sync.Mutex
	generation     uint64
	entries        map[string]*oauthEntry
}

func newOAuthCache(tlsConfig *tls.Config, dialContext relay.DialContextFunc,
	now func() time.Time) *oauthCache {
	if dialContext == nil {
		dialContext = (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialContext,
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: oauthRefreshTimeout,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          16,
	}
	return &oauthCache{
		client: &http.Client{
			Transport: transport,
			Timeout:   oauthRefreshTimeout,
		},
		now:            now,
		pruneThreshold: oauthPruneThreshold,
		entries:        map[string]*oauthEntry{},
	}
}

func (cache *oauthCache) clear(generation uint64) {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	cache.generation = generation
	cache.entries = map[string]*oauthEntry{}
}

func (cache *oauthCache) maxEntries() int {
	if cache.pruneThreshold > 0 {
		return cache.pruneThreshold
	}
	return oauthPruneThreshold
}

func (cache *oauthCache) pruneLocked(now time.Time, maxSize int) {
	for key, entry := range cache.entries {
		if entry.active > 0 || !entry.mutex.TryLock() {
			continue
		}
		stale := entry.accessToken == "" || !now.Before(entry.expiresAt)
		entry.mutex.Unlock()
		if stale {
			delete(cache.entries, key)
		}
	}
	for len(cache.entries) > maxSize {
		var victimKey string
		var victimExpiry time.Time
		found := false
		for key, entry := range cache.entries {
			if entry.active > 0 || !entry.mutex.TryLock() {
				continue
			}
			expiresAt := entry.expiresAt
			entry.mutex.Unlock()
			if !found || expiresAt.Before(victimExpiry) {
				victimKey = key
				victimExpiry = expiresAt
				found = true
			}
		}
		if !found {
			return
		}
		delete(cache.entries, victimKey)
	}
}

func (cache *oauthCache) entryFor(key string, generation uint64) (*oauthEntry, error) {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	if generation != cache.generation {
		return nil, errVaultChanged
	}
	if entry, ok := cache.entries[key]; ok {
		entry.active++
		return entry, nil
	}
	limit := cache.maxEntries()
	if len(cache.entries) >= limit {
		cache.pruneLocked(cache.now(), limit-1)
	}
	entry := &oauthEntry{active: 1}
	cache.entries[key] = entry
	return entry, nil
}

func (cache *oauthCache) releaseEntry(entry *oauthEntry) {
	cache.mutex.Lock()
	entry.active--
	cache.mutex.Unlock()
}

// cachedToken returns a valid cached access token when the vault generation
// still matches. The caller must hold `entry.mutex`.
func (cache *oauthCache) cachedToken(entry *oauthEntry,
	generation uint64) (string, bool, error) {
	cache.mutex.Lock()
	current := generation == cache.generation
	cache.mutex.Unlock()
	if !current {
		return "", false, errVaultChanged
	}
	if entry.accessToken != "" &&
		cache.now().Add(oauthRefreshMargin).Before(entry.expiresAt) {
		return entry.accessToken, true, nil
	}
	return "", false, nil
}

// commit stores the token only when the vault generation still matches.
// The caller must hold `entry.mutex`.
func (cache *oauthCache) commit(key string, entry *oauthEntry,
	generation uint64, accessToken string, expiresAt time.Time,
	rotatedKey string) bool {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	if generation != cache.generation {
		return false
	}
	entry.accessToken = accessToken
	entry.expiresAt = expiresAt
	if rotatedKey != "" {
		cache.entries[rotatedKey] = &oauthEntry{
			accessToken: accessToken,
			expiresAt:   expiresAt,
		}
		if cache.entries[key] == entry {
			delete(cache.entries, key)
		}
	} else {
		cache.entries[key] = entry
	}
	limit := cache.maxEntries()
	if len(cache.entries) > limit {
		cache.pruneLocked(cache.now(), limit)
	}
	return true
}

type tokenExchangeResult struct {
	accessToken         string
	expiresAt           time.Time
	rotatedRefreshToken string
	rotatedKey          string
}

func (cache *oauthCache) fetchCachedToken(
	ctx context.Context,
	generation uint64,
	key string,
	fetch func(ctx context.Context) (tokenExchangeResult, error),
) (accessToken, rotatedRefreshToken string, err error) {
	entry, err := cache.entryFor(key, generation)
	if err != nil {
		return "", "", err
	}
	defer cache.releaseEntry(entry)
	entry.mutex.Lock()
	defer entry.mutex.Unlock()

	if token, ok, err := cache.cachedToken(entry, generation); err != nil {
		return "", "", err
	} else if ok {
		return token, "", nil
	}

	result, err := fetch(ctx)
	if err != nil {
		return "", "", err
	}
	if !cache.commit(key, entry, generation, result.accessToken,
		result.expiresAt, result.rotatedKey) {
		return "", "", errVaultChanged
	}
	return result.accessToken, result.rotatedRefreshToken, nil
}

func (cache *oauthCache) postTokenEndpoint(
	ctx context.Context,
	endpointKind, endpointURL, contentType, authorization, requestBody string,
) (statusCode int, status string, body []byte, err error) {
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost,
		endpointURL, strings.NewReader(requestBody))
	if err != nil {
		return 0, "", nil, fmt.Errorf("invalid %s URL: %w", endpointKind, err)
	}
	httpRequest.Header.Set("Content-Type", contentType)
	httpRequest.Header.Set("Accept", "application/json")
	if authorization != "" {
		httpRequest.Header.Set("Authorization", authorization)
	}

	response, err := cache.client.Do(httpRequest)
	if err != nil {
		return 0, "", nil, fmt.Errorf(
			"%s endpoint failed: %w", endpointKind, err)
	}
	defer response.Body.Close()

	body, err = io.ReadAll(io.LimitReader(response.Body, oauthMaxResponseBytes))
	if err != nil {
		return 0, "", nil, fmt.Errorf("cannot read %s response: %w",
			endpointKind, err)
	}
	return response.StatusCode, response.Status, body, nil
}

func formatTokenEndpointError(
	endpointKind, status, errCode, errDescription, message string,
) error {
	if errCode != "" {
		if errDescription != "" {
			return fmt.Errorf("%s: %s", errCode, errDescription)
		}
		return fmt.Errorf("%s", errCode)
	}
	if message != "" {
		return fmt.Errorf("%s", message)
	}
	return fmt.Errorf("%s endpoint returned %s", endpointKind, status)
}

func oauthCacheKey(request oauthRequest, refreshToken string) string {
	credentialKey := vault.InmateCredentialKey(
		request.inmate, request.profile, request.variable)
	return credentialKey + "|" + request.tokenURL + "|" +
		request.clientID + "|" + vault.Digest(refreshToken)
}

type oauthTokenResponse struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int64  `json:"expires_in"`
	RefreshToken     string `json:"refresh_token"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func oauthLifetime(expiresIn int64) (time.Duration, bool) {
	if expiresIn <= 0 {
		return 0, false
	}
	if expiresIn > oauthMaxLifetimeSeconds {
		expiresIn = oauthMaxLifetimeSeconds
	}
	return time.Duration(expiresIn) * time.Second, true
}

func (cache *oauthCache) accessToken(ctx context.Context, generation uint64,
	request oauthRequest) (accessToken, rotatedRefreshToken string, err error) {
	key := oauthCacheKey(request, request.refreshToken)
	return cache.fetchCachedToken(ctx, generation, key,
		func(ctx context.Context) (tokenExchangeResult, error) {
			form := url.Values{}
			form.Set("grant_type", "refresh_token")
			form.Set("refresh_token", request.refreshToken)
			if request.clientID != "" {
				form.Set("client_id", request.clientID)
			}
			if request.clientSecret != "" {
				form.Set("client_secret", request.clientSecret)
			}

			statusCode, status, body, err := cache.postTokenEndpoint(
				ctx, "token", request.tokenURL,
				"application/x-www-form-urlencoded", "", form.Encode())
			if err != nil {
				return tokenExchangeResult{}, err
			}

			var parsed oauthTokenResponse
			_ = json.Unmarshal(body, &parsed)
			if statusCode != http.StatusOK {
				return tokenExchangeResult{}, formatTokenEndpointError(
					"token", status, parsed.Error, parsed.ErrorDescription, "")
			}
			if parsed.AccessToken == "" {
				return tokenExchangeResult{},
					fmt.Errorf("token response had no access_token")
			}

			lifetime, ok := oauthLifetime(parsed.ExpiresIn)
			if !ok {
				lifetime = oauthDefaultLifetime
			}
			result := tokenExchangeResult{
				accessToken: parsed.AccessToken,
				expiresAt:   cache.now().Add(lifetime),
			}
			if parsed.RefreshToken != "" &&
				parsed.RefreshToken != request.refreshToken {
				result.rotatedRefreshToken = parsed.RefreshToken
				result.rotatedKey = oauthCacheKey(request, parsed.RefreshToken)
			}
			return result, nil
		})
}

type exchangeRequest struct {
	inmate      string
	profile     string
	variable    string
	exchangeURL string
	credential  string
}

type exchangeTokenResponse struct {
	AccessToken      string `json:"accessToken"`
	AccessTokenSnake string `json:"access_token"`
	ExpiresIn        int64  `json:"expiresIn"`
	ExpiresInSnake   int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
	Message          string `json:"message"`
}

func exchangeCacheKey(request exchangeRequest) string {
	return vault.InmateCredentialKey(request.inmate, request.profile, request.variable) +
		"|exchange|" + request.exchangeURL + "|" + vault.Digest(request.credential)
}

func (cache *oauthCache) exchangeBearerToken(ctx context.Context,
	generation uint64, request exchangeRequest) (string, error) {
	key := exchangeCacheKey(request)
	token, _, err := cache.fetchCachedToken(ctx, generation, key,
		func(ctx context.Context) (tokenExchangeResult, error) {
			statusCode, status, body, err := cache.postTokenEndpoint(
				ctx, "exchange", request.exchangeURL,
				"application/json", "Bearer "+request.credential, "{}")
			if err != nil {
				return tokenExchangeResult{}, err
			}

			var parsed exchangeTokenResponse
			_ = json.Unmarshal(body, &parsed)
			if statusCode != http.StatusOK {
				return tokenExchangeResult{}, formatTokenEndpointError(
					"exchange", status,
					parsed.Error, parsed.ErrorDescription, parsed.Message)
			}

			accessToken := parsed.AccessToken
			if accessToken == "" {
				accessToken = parsed.AccessTokenSnake
			}
			if accessToken == "" {
				return tokenExchangeResult{},
					fmt.Errorf("exchange response had no accessToken")
			}

			expiresIn := parsed.ExpiresIn
			if expiresIn <= 0 {
				expiresIn = parsed.ExpiresInSnake
			}
			var expiresAt time.Time
			if lifetime, ok := oauthLifetime(expiresIn); ok {
				expiresAt = cache.now().Add(lifetime)
			} else if exp, ok := jwtExpiry(accessToken); ok {
				expiresAt = exp
			} else {
				expiresAt = cache.now().Add(oauthDefaultLifetime)
			}
			return tokenExchangeResult{
				accessToken: accessToken,
				expiresAt:   expiresAt,
			}, nil
		})
	return token, err
}

func jwtExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return time.Time{}, false
		}
	}
	var claims struct {
		Exp float64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return time.Time{}, false
	}
	if math.IsNaN(claims.Exp) || math.IsInf(claims.Exp, 0) ||
		claims.Exp <= 0 || claims.Exp >= float64(math.MaxInt64) {
		return time.Time{}, false
	}
	expiresAt := time.Unix(int64(claims.Exp), 0)
	if !expiresAt.After(time.Unix(0, 0)) {
		return time.Time{}, false
	}
	return expiresAt, true
}
