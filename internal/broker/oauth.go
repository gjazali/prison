package broker

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"prison/internal/vault"
)

const (
	oauthRefreshTimeout   = 15 * time.Second
	oauthRefreshMargin    = 60 * time.Second
	oauthDefaultLifetime  = 5 * time.Minute
	oauthMaxResponseBytes = 1 << 20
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
	accessToken string
	expiresAt   time.Time
}

type oauthCache struct {
	client  *http.Client
	now     func() time.Time
	mutex   sync.Mutex
	entries map[string]*oauthEntry
}

func newOAuthCache(tlsConfig *tls.Config, now func() time.Time) *oauthCache {
	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: oauthRefreshTimeout,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          16,
	}
	return &oauthCache{
		client:  &http.Client{Transport: transport, Timeout: oauthRefreshTimeout},
		now:     now,
		entries: map[string]*oauthEntry{},
	}
}

func (cache *oauthCache) clear() {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	cache.entries = map[string]*oauthEntry{}
}

func (cache *oauthCache) pruneExpiredLocked(now time.Time) {
	for key, entry := range cache.entries {
		if !entry.mutex.TryLock() {
			continue
		}
		expired := !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt)
		entry.mutex.Unlock()
		if expired {
			delete(cache.entries, key)
		}
	}
}

func (cache *oauthCache) deleteKey(key string, target *oauthEntry) {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	if cache.entries[key] == target {
		delete(cache.entries, key)
	}
}

func (cache *oauthCache) entryFor(key string) *oauthEntry {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	cache.pruneExpiredLocked(cache.now())
	entry, ok := cache.entries[key]
	if !ok {
		entry = &oauthEntry{}
		cache.entries[key] = entry
	}
	return entry
}

func (cache *oauthCache) seed(key, accessToken string, expiresAt time.Time) {
	entry := cache.entryFor(key)
	entry.mutex.Lock()
	entry.accessToken = accessToken
	entry.expiresAt = expiresAt
	entry.mutex.Unlock()
}

func oauthCacheKey(request oauthRequest, refreshToken string) string {
	return vault.InmateCredentialKey(request.inmate, request.profile, request.variable) +
		"|" + request.tokenURL + "|" + request.clientID + "|" + vault.Digest(refreshToken)
}

type oauthTokenResponse struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int    `json:"expires_in"`
	RefreshToken     string `json:"refresh_token"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (cache *oauthCache) accessToken(ctx context.Context,
	request oauthRequest) (accessToken, rotatedRefreshToken string, err error) {
	key := oauthCacheKey(request, request.refreshToken)
	entry := cache.entryFor(key)
	entry.mutex.Lock()
	defer entry.mutex.Unlock()

	if entry.accessToken != "" &&
		cache.now().Add(oauthRefreshMargin).Before(entry.expiresAt) {
		return entry.accessToken, "", nil
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", request.refreshToken)
	if request.clientID != "" {
		form.Set("client_id", request.clientID)
	}
	if request.clientSecret != "" {
		form.Set("client_secret", request.clientSecret)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost,
		request.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", fmt.Errorf("invalid token URL: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	httpRequest.Header.Set("Accept", "application/json")

	response, err := cache.client.Do(httpRequest)
	if err != nil {
		return "", "", fmt.Errorf("token endpoint failed: %w", err)
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, oauthMaxResponseBytes))
	if err != nil {
		return "", "", fmt.Errorf("cannot read token response: %w", err)
	}

	var parsed oauthTokenResponse
	_ = json.Unmarshal(body, &parsed)

	if response.StatusCode != http.StatusOK {
		if parsed.Error != "" {
			if parsed.ErrorDescription != "" {
				return "", "", fmt.Errorf("%s: %s", parsed.Error, parsed.ErrorDescription)
			}
			return "", "", fmt.Errorf("%s", parsed.Error)
		}
		return "", "", fmt.Errorf("token endpoint returned %s", response.Status)
	}
	if parsed.AccessToken == "" {
		return "", "", fmt.Errorf("token response had no access_token")
	}

	lifetime := time.Duration(parsed.ExpiresIn) * time.Second
	if lifetime <= 0 {
		lifetime = oauthDefaultLifetime
	}
	expiresAt := cache.now().Add(lifetime)
	entry.accessToken = parsed.AccessToken
	entry.expiresAt = expiresAt

	if parsed.RefreshToken != "" && parsed.RefreshToken != request.refreshToken {
		rotatedRefreshToken = parsed.RefreshToken
		cache.seed(oauthCacheKey(request, rotatedRefreshToken), parsed.AccessToken, expiresAt)
		cache.deleteKey(key, entry)
	}
	return parsed.AccessToken, rotatedRefreshToken, nil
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
	ExpiresIn        int    `json:"expiresIn"`
	ExpiresInSnake   int    `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
	Message          string `json:"message"`
}

func exchangeCacheKey(request exchangeRequest) string {
	return vault.InmateCredentialKey(request.inmate, request.profile, request.variable) +
		"|exchange|" + request.exchangeURL + "|" + vault.Digest(request.credential)
}

func (cache *oauthCache) exchangeBearerToken(ctx context.Context,
	request exchangeRequest) (string, error) {
	key := exchangeCacheKey(request)
	entry := cache.entryFor(key)
	entry.mutex.Lock()
	defer entry.mutex.Unlock()

	if entry.accessToken != "" &&
		cache.now().Add(oauthRefreshMargin).Before(entry.expiresAt) {
		return entry.accessToken, nil
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost,
		request.exchangeURL, strings.NewReader("{}"))
	if err != nil {
		return "", fmt.Errorf("invalid exchange URL: %w", err)
	}
	httpRequest.Header.Set("Authorization", "Bearer "+request.credential)
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Accept", "application/json")

	response, err := cache.client.Do(httpRequest)
	if err != nil {
		return "", fmt.Errorf("exchange endpoint failed: %w", err)
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, oauthMaxResponseBytes))
	if err != nil {
		return "", fmt.Errorf("cannot read exchange response: %w", err)
	}

	var parsed exchangeTokenResponse
	_ = json.Unmarshal(body, &parsed)

	if response.StatusCode != http.StatusOK {
		if parsed.Error != "" {
			if parsed.ErrorDescription != "" {
				return "", fmt.Errorf("%s: %s", parsed.Error, parsed.ErrorDescription)
			}
			return "", fmt.Errorf("%s", parsed.Error)
		}
		if parsed.Message != "" {
			return "", fmt.Errorf("%s", parsed.Message)
		}
		return "", fmt.Errorf("exchange endpoint returned %s", response.Status)
	}

	accessToken := parsed.AccessToken
	if accessToken == "" {
		accessToken = parsed.AccessTokenSnake
	}
	if accessToken == "" {
		return "", fmt.Errorf("exchange response had no accessToken")
	}

	expiresIn := parsed.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = parsed.ExpiresInSnake
	}
	var expiresAt time.Time
	switch {
	case expiresIn > 0:
		expiresAt = cache.now().Add(time.Duration(expiresIn) * time.Second)
	default:
		if exp, ok := jwtExpiry(accessToken); ok {
			expiresAt = exp
		} else {
			expiresAt = cache.now().Add(oauthDefaultLifetime)
		}
	}

	entry.accessToken = accessToken
	entry.expiresAt = expiresAt
	return accessToken, nil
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
	if math.IsNaN(claims.Exp) || math.IsInf(claims.Exp, 0) || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(claims.Exp), 0), true
}
