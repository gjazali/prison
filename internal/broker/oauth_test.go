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
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/protocol"
	"prison/internal/state"
	"prison/internal/vault"
)

func TestInmateAndOAuthRejectRestrictedAddresses(t *testing.T) {
	var upstreamHits atomic.Int32
	var tokenHits atomic.Int32
	var upstream, tokenServer *httptest.Server

	h := newHarness(t, func(h *harness, options *Options) {
		options.AllowLoopbackEgress = false
		upstream = h.newTLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			io.WriteString(w, "should not reach")
		}))
		tokenServer = h.newTLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenHits.Add(1)
			json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok",
				"expires_in":   3600,
			})
		}))
		h.putInmateCredentials(
			&vault.InmateCredential{
				Inmate:   "direct",
				Variable: "API_KEY",
				Value:    "sk-test",
			},
			&vault.InmateCredential{
				Inmate:   "oauth-inmate",
				Variable: "REFRESH",
				Value:    "rt-1",
			},
			&vault.InmateCredential{
				Inmate:   "exchange-inmate",
				Variable: "TOKEN",
				Value:    "gho_123",
			},
		)
		profile := &state.Profile{
			Inmates: []state.InmateRoute{
				{
					Name:     "direct",
					Upstream: hostPort(upstream),
					Credentials: []state.CredentialSpec{
						{Variable: "API_KEY", Header: "Authorization", Prefix: "Bearer "},
					},
				},
				{
					Name:     "oauth-inmate",
					Upstream: hostPort(upstream),
					Credentials: []state.CredentialSpec{
						{
							Variable: "REFRESH",
							Header:   "Authorization",
							Prefix:   "Bearer ",
							TokenURL: tokenServer.URL + "/token",
						},
					},
				},
				{
					Name:     "exchange-inmate",
					Upstream: hostPort(upstream),
					Credentials: []state.CredentialSpec{
						{
							Variable:    "TOKEN",
							Header:      "Authorization",
							Prefix:      "Bearer ",
							ExchangeURL: tokenServer.URL + "/exchange",
						},
					},
				},
			},
			Written: time.Now(),
		}
		if err := h.project.SaveProfile(profile); err != nil {
			t.Fatal(err)
		}
	})
	h.unlock()

	directClient := h.tunnelClient(protocol.InmateHost("direct"))
	resp, err := directClient.Get("http://x/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("direct inmate status = %d, want 403", resp.StatusCode)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("upstreamHits = %d, want 0", upstreamHits.Load())
	}
	entry := h.waitForEntry(brokerlog.KindInmate, func(entry brokerlog.Entry) bool {
		return entry.Inmate == "direct"
	})
	if entry.Outcome != outcomeDeniedRestricted {
		t.Fatalf("direct inmate outcome = %q, want %q", entry.Outcome, outcomeDeniedRestricted)
	}

	oauthClient := h.tunnelClient(protocol.InmateHost("oauth-inmate"))
	resp, err = oauthClient.Get("http://x/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("oauth inmate status = %d, want 503 (%s)", resp.StatusCode, body)
	}
	if tokenHits.Load() != 0 {
		t.Fatalf("tokenHits = %d, want 0", tokenHits.Load())
	}
	if !strings.Contains(string(body), "restricted host address") {
		t.Fatalf("oauth error body = %q, want restricted host address error", body)
	}

	exchangeClient := h.tunnelClient(protocol.InmateHost("exchange-inmate"))
	resp, err = exchangeClient.Get("http://x/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("exchange inmate status = %d, want 503 (%s)", resp.StatusCode, body)
	}
	if tokenHits.Load() != 0 {
		t.Fatalf("tokenHits after exchange = %d, want 0", tokenHits.Load())
	}
	if !strings.Contains(string(body), "restricted host address") {
		t.Fatalf("exchange error body = %q, want restricted host address error", body)
	}
}

func TestOAuthStaleRotationDoesNotRepopulateCacheAfterLock(t *testing.T) {
	directory := shortTempDir(t)
	root, err := state.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	created, err := vault.Create(root.VaultFile(), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := created.PutInmateCredential(&vault.InmateCredential{
		Inmate:   "agy",
		Variable: "OAUTH_REFRESH",
		Value:    "rt-1",
	}); err != nil {
		t.Fatal(err)
	}
	created.Lock()

	inFlight := make(chan struct{})
	release := make(chan struct{})
	cert, pool := newTestCertificate(t)
	tokenServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inFlight)
		<-release
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "at-rotated",
			"expires_in":    3600,
			"refresh_token": "rt-2",
		})
	}))
	tokenServer.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	tokenServer.StartTLS()
	defer tokenServer.Close()

	b := newBroker(context.Background(), Options{
		Root:                root,
		AllowLoopbackEgress: true,
		UpstreamTLSConfig:   &tls.Config{RootCAs: pool},
	})
	if err := b.vaults.unlock(testPassphrase); err != nil {
		t.Fatal(err)
	}

	specs := []state.CredentialSpec{{
		Variable: "OAUTH_REFRESH",
		Header:   "Authorization",
		Prefix:   "Bearer ",
		TokenURL: tokenServer.URL + "/token",
	}}
	type result struct {
		refusal string
		ok      bool
	}
	done := make(chan result, 1)
	go func() {
		_, _, refusal, ok := b.vaults.chooseInmateCredential(
			context.Background(), nil, "agy", specs)
		done <- result{refusal: refusal, ok: ok}
	}()

	select {
	case <-inFlight:
	case got := <-done:
		t.Fatalf("chooseInmateCredential ended before reaching token server: %+v",
			got)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for token request")
	}
	b.vaults.lock()
	close(release)

	got := <-done
	if got.ok {
		t.Fatal("chooseInmateCredential succeeded after lock, want refusal")
	}
	if !strings.Contains(got.refusal, "vault is locked") {
		t.Fatalf("refusal = %q, want locked-vault message", got.refusal)
	}
	b.vaults.oauth.mutex.Lock()
	entries := len(b.vaults.oauth.entries)
	b.vaults.oauth.mutex.Unlock()
	if entries != 0 {
		t.Fatalf("oauth cache has %d entries after lock, want 0", entries)
	}
}

func TestOAuthPreemptedRequestAbortsAfterLock(t *testing.T) {
	directory := shortTempDir(t)
	root, err := state.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	created, err := vault.Create(root.VaultFile(), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	created.Lock()

	var hits atomic.Int32
	cert, pool := newTestCertificate(t)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	server.StartTLS()
	defer server.Close()

	b := newBroker(context.Background(), Options{
		Root:                root,
		AllowLoopbackEgress: true,
		UpstreamTLSConfig:   &tls.Config{RootCAs: pool},
	})
	if err := b.vaults.unlock(testPassphrase); err != nil {
		t.Fatal(err)
	}
	_, generation := b.vaults.currentVaultWithGeneration()
	b.vaults.lock()

	_, _, err = b.vaults.oauth.accessToken(context.Background(), generation, oauthRequest{
		inmate:       "agy",
		profile:      vault.DefaultInmateProfile,
		variable:     "OAUTH_REFRESH",
		tokenURL:     server.URL + "/token",
		refreshToken: "rt-1",
	})
	if !errors.Is(err, errVaultChanged) {
		t.Fatalf("accessToken err = %v, want errVaultChanged", err)
	}
	_, err = b.vaults.oauth.exchangeBearerToken(context.Background(), generation, exchangeRequest{
		inmate:      "copilot-cli",
		profile:     vault.DefaultInmateProfile,
		variable:    "TOKEN",
		exchangeURL: server.URL + "/exchange",
		credential:  "gho_123",
	})
	if !errors.Is(err, errVaultChanged) {
		t.Fatalf("exchangeBearerToken err = %v, want errVaultChanged", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream hits = %d, want 0", hits.Load())
	}
	b.vaults.oauth.mutex.Lock()
	entries := len(b.vaults.oauth.entries)
	b.vaults.oauth.mutex.Unlock()
	if entries != 0 {
		t.Fatalf("oauth cache has %d entries, want 0", entries)
	}
}

func TestOAuthCachedFastPathAndReloadRejectStaleGeneration(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cache := newOAuthCache(nil, nil, func() time.Time { return now })
	cache.clear(1)
	entry, err := cache.entryFor("k", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.releaseEntry(entry)
	entry.mutex.Lock()
	if !cache.commit("k", entry, 1, "live-token", now.Add(time.Hour), "") {
		entry.mutex.Unlock()
		t.Fatal("commit(gen=1) = false, want true")
	}
	entry.mutex.Unlock()

	cache.clear(2)
	entry.mutex.Lock()
	token, ok, err := cache.cachedToken(entry, 1)
	entry.mutex.Unlock()
	if ok || token != "" || !errors.Is(err, errVaultChanged) {
		t.Fatalf("cachedToken(stale) = (%q, %v, %v), want errVaultChanged",
			token, ok, err)
	}

	directory := shortTempDir(t)
	root, err := state.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	created, err := vault.Create(root.VaultFile(), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := created.PutInmateCredential(&vault.InmateCredential{
		Inmate:   "agy",
		Variable: "OAUTH_REFRESH",
		Value:    "rt-1",
	}); err != nil {
		t.Fatal(err)
	}
	created.Lock()

	inFlight := make(chan struct{})
	release := make(chan struct{})
	cert, pool := newTestCertificate(t)
	tokenServer := httptest.NewUnstartedServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			close(inFlight)
			<-release
			json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "at-stale",
				"expires_in":    3600,
				"refresh_token": "rt-2",
			})
		}))
	tokenServer.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	tokenServer.StartTLS()
	defer tokenServer.Close()

	b := newBroker(context.Background(), Options{
		Root:                root,
		AllowLoopbackEgress: true,
		UpstreamTLSConfig:   &tls.Config{RootCAs: pool},
	})
	defer b.vaults.lock()
	if err := b.vaults.unlock(testPassphrase); err != nil {
		t.Fatal(err)
	}
	specs := []state.CredentialSpec{{
		Variable: "OAUTH_REFRESH",
		Header:   "Authorization",
		Prefix:   "Bearer ",
		TokenURL: tokenServer.URL + "/token",
	}}
	done := make(chan bool, 1)
	go func() {
		_, _, _, ok := b.vaults.chooseInmateCredential(
			context.Background(), nil, "agy", specs)
		done <- ok
	}()
	select {
	case <-inFlight:
	case ok := <-done:
		t.Fatalf("chooseInmateCredential ended before reaching token server: ok=%v",
			ok)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for token request")
	}
	if err := b.vaults.reload(); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	if <-done {
		t.Fatal("chooseInmateCredential succeeded after reload, want refusal")
	}
	b.vaults.oauth.mutex.Lock()
	entries := len(b.vaults.oauth.entries)
	b.vaults.oauth.mutex.Unlock()
	if entries != 0 {
		t.Fatalf("oauth cache has %d entries after reload, want 0", entries)
	}
}

func TestInmateOAuthRefreshAndRotation(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	tokenCalls := 0
	var seenRefreshTokens []string
	var seenClientID, seenClientSecret string
	failRefresh := false

	recorder := &upstreamRecorder{}
	var tokenServer *httptest.Server
	h := newHarness(t, func(h *harness, options *Options) {
		options.Now = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		tokenServer = h.newTLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			tokenCalls++
			call := tokenCalls
			seenRefreshTokens = append(seenRefreshTokens, r.FormValue("refresh_token"))
			seenClientID = r.FormValue("client_id")
			seenClientSecret = r.FormValue("client_secret")
			shouldFail := failRefresh
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			if shouldFail {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":"invalid_grant","error_description":"token revoked"}`)
				return
			}
			if call == 1 {
				io.WriteString(w, `{"access_token":"acc-1","expires_in":3600,"refresh_token":"rt-2"}`)
				return
			}
			io.WriteString(w, `{"access_token":"acc-2","expires_in":3600}`)
		}))
		upstream := h.newTLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			recorder.record(r)
			io.WriteString(w, "ok")
		}))
		profile := &state.Profile{
			Inmates: []state.InmateRoute{{
				Name:       "agy",
				Upstream:   hostPort(upstream),
				PathPrefix: "/",
				Credentials: []state.CredentialSpec{{
					Variable: "OAUTH_REFRESH",
					Header:   "Authorization",
					Prefix:   "Bearer ",
					TokenURL: tokenServer.URL + "/token",
					ClientID: "manifest-client-id",
				}},
			}},
		}
		if err := h.project.SaveProfile(profile); err != nil {
			t.Fatal(err)
		}
		h.putInmateCredentials(&vault.InmateCredential{
			Inmate:   "agy",
			Variable: "OAUTH_REFRESH",
			Value:    "rt-1",
			OAuth: &vault.InmateOAuthSpec{
				ClientSecret: "super-client-secret",
			},
		})
	})
	h.unlock()
	client := h.tunnelClient(protocol.InmateHost("agy"))

	resp, err := client.Get("http://x/call-1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || recorder.header("Authorization") != "Bearer acc-1" {
		t.Fatalf("call 1: status=%d auth=%q", resp.StatusCode, recorder.header("Authorization"))
	}

	resp, err = client.Get("http://x/call-2")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || recorder.header("Authorization") != "Bearer acc-1" {
		t.Fatalf("call 2: status=%d auth=%q", resp.StatusCode, recorder.header("Authorization"))
	}

	mu.Lock()
	callsBeforeExpiry := tokenCalls
	mu.Unlock()
	if callsBeforeExpiry != 1 {
		t.Fatalf("tokenCalls before expiry = %d, want 1", callsBeforeExpiry)
	}

	opened, err := vault.Open(h.root.VaultFile(), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	stored, found, err := opened.InmateCredential("agy", vault.DefaultInmateProfile, "OAUTH_REFRESH")
	opened.Lock()
	if err != nil || !found || stored.Value != "rt-2" {
		t.Fatalf("stored refresh token = %+v, %v, %v, want rt-2", stored, found, err)
	}

	mu.Lock()
	now = now.Add(3550 * time.Second)
	mu.Unlock()

	resp, err = client.Get("http://x/call-3")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || recorder.header("Authorization") != "Bearer acc-2" {
		t.Fatalf("call 3: status=%d auth=%q", resp.StatusCode, recorder.header("Authorization"))
	}

	mu.Lock()
	if tokenCalls != 2 || len(seenRefreshTokens) != 2 ||
		seenRefreshTokens[0] != "rt-1" || seenRefreshTokens[1] != "rt-2" ||
		seenClientID != "manifest-client-id" || seenClientSecret != "super-client-secret" {
		t.Fatalf("token calls=%d rts=%v cid=%q csec=%q",
			tokenCalls, seenRefreshTokens, seenClientID, seenClientSecret)
	}
	failRefresh = true
	now = now.Add(3600 * time.Second)
	mu.Unlock()

	resp, err = client.Get("http://x/call-4")
	if err != nil {
		t.Fatal(err)
	}
	msg := errorMessage(t, resp)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(msg, "invalid_grant") {
		t.Fatalf("failed refresh: status=%d msg=%q", resp.StatusCode, msg)
	}
	if strings.Contains(msg, "rt-2") || strings.Contains(msg, "super-client-secret") {
		t.Fatalf("error leaked secret: %q", msg)
	}
}

func makeTestJWT(exp time.Time, sub string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(
		fmt.Sprintf(`{"sub":%q,"exp":%d}`, sub, exp.Unix()),
	))
	return header + "." + payload + ".sig"
}

func TestInmateCredentialExchange(t *testing.T) {
	recorder := &upstreamRecorder{}
	var mu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	exchangeCalls := 0
	var seenAuth, seenContentType, seenBody string
	failExchange := false

	jwt1 := makeTestJWT(now.Add(10*time.Minute), "user-1")
	jwt2 := makeTestJWT(now.Add(20*time.Minute), "user-1")

	h := newHarness(t, func(h *harness, options *Options) {
		options.Now = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		h.createVault()
		exchangeServer := h.newTLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawBody, _ := io.ReadAll(r.Body)
			mu.Lock()
			exchangeCalls++
			call := exchangeCalls
			seenAuth = r.Header.Get("Authorization")
			seenContentType = r.Header.Get("Content-Type")
			seenBody = string(rawBody)
			shouldFail := failExchange
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			if shouldFail {
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{"message":"invalid api key"}`)
				return
			}
			if call == 1 {
				io.WriteString(w, `{"accessToken":"`+jwt1+`"}`)
				return
			}
			io.WriteString(w, `{"accessToken":"`+jwt2+`"}`)
		}))
		upstream := h.newTLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			recorder.record(r)
			io.WriteString(w, "ok")
		}))
		profile := &state.Profile{
			Inmates: []state.InmateRoute{{
				Name:       "cursor-cli",
				Upstream:   hostPort(upstream),
				PathPrefix: "/",
				Credentials: []state.CredentialSpec{{
					Variable:    "CURSOR_API_KEY",
					Header:      "Authorization",
					Prefix:      "Bearer ",
					ExchangeURL: exchangeServer.URL + "/auth/exchange_user_api_key",
				}},
			}},
		}
		if err := h.project.SaveProfile(profile); err != nil {
			t.Fatal(err)
		}
		h.putInmateCredentials(&vault.InmateCredential{
			Inmate:   "cursor-cli",
			Variable: "CURSOR_API_KEY",
			Value:    "key_secret_123",
		})
	})
	h.unlock()
	client := h.tunnelClient(protocol.InmateHost("cursor-cli"))

	resp, err := client.Get("http://x/agent.v1.AgentService/Run")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || recorder.header("Authorization") != "Bearer "+jwt1 {
		t.Fatalf("call 1: status=%d auth=%q", resp.StatusCode, recorder.header("Authorization"))
	}

	mu.Lock()
	gotAuth, gotCT, gotBody := seenAuth, seenContentType, seenBody
	mu.Unlock()
	if gotAuth != "Bearer key_secret_123" || gotCT != "application/json" || gotBody != "{}" {
		t.Fatalf("exchange request: auth=%q ct=%q body=%q", gotAuth, gotCT, gotBody)
	}

	resp, err = client.Get("http://x/agent.v1.AgentService/GetUsableModels")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || recorder.header("Authorization") != "Bearer "+jwt1 {
		t.Fatalf("call 2: status=%d auth=%q", resp.StatusCode, recorder.header("Authorization"))
	}
	mu.Lock()
	callsBeforeExpiry := exchangeCalls
	mu.Unlock()
	if callsBeforeExpiry != 1 {
		t.Fatalf("exchangeCalls before expiry = %d, want 1", callsBeforeExpiry)
	}

	// Advance within the 60s refresh margin of jwt1's 10-minute exp.
	mu.Lock()
	now = now.Add(9*time.Minute + 30*time.Second)
	mu.Unlock()

	resp, err = client.Get("http://x/agent.v1.AgentService/Run")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || recorder.header("Authorization") != "Bearer "+jwt2 {
		t.Fatalf("call 3 after expiry: status=%d auth=%q", resp.StatusCode, recorder.header("Authorization"))
	}

	// Advance past jwt2's exp and trigger an exchange error.
	mu.Lock()
	now = now.Add(15 * time.Minute)
	failExchange = true
	mu.Unlock()

	resp, err = client.Get("http://x/agent.v1.AgentService/Run")
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, resp, http.StatusServiceUnavailable,
		"cannot exchange credential for the cursor-cli inmate: invalid api key")
}

func TestOAuthCacheDirectUnitPaths(t *testing.T) {
	now := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	var (
		mu           sync.Mutex
		status       int
		responseBody string
	)
	setResponse := func(code int, body string) {
		mu.Lock()
		status = code
		responseBody = body
		mu.Unlock()
	}
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		mu.Lock()
		code := status
		body := responseBody
		mu.Unlock()
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()

	cache := newOAuthCache(nil, nil, func() time.Time { return now })

	setResponse(http.StatusOK, `{"access_token":"tok-default","expires_in":0}`)
	req := oauthRequest{
		inmate:       "codex",
		profile:      "default",
		variable:     "REFRESH",
		tokenURL:     server.URL + "/token",
		refreshToken: "rt-default",
	}
	tok, rot, err := cache.accessToken(context.Background(), 0, req)
	if err != nil || tok != "tok-default" || rot != "" {
		t.Fatalf("accessToken(default lifetime) = (%q, %q, %v)", tok, rot, err)
	}
	now = now.Add(oauthDefaultLifetime - oauthRefreshMargin - time.Second)
	tok, _, err = cache.accessToken(context.Background(), 0, req)
	if err != nil || tok != "tok-default" || hits.Load() != 1 {
		t.Fatalf("cached hit = (%q, %v), hits=%d", tok, err, hits.Load())
	}

	reqErr := oauthRequest{
		inmate:       "codex",
		profile:      "default",
		variable:     "REFRESH",
		tokenURL:     server.URL + "/token",
		refreshToken: "rt-err",
	}
	setResponse(http.StatusBadRequest, `{"error":"invalid_client"}`)
	if _, _, err := cache.accessToken(context.Background(), 0, reqErr); err == nil ||
		err.Error() != "invalid_client" {
		t.Fatalf("error-only = %v, want invalid_client", err)
	}
	setResponse(http.StatusInternalServerError, `not json`)
	if _, _, err := cache.accessToken(context.Background(), 0, reqErr); err == nil ||
		!strings.Contains(err.Error(), "token endpoint returned 500") {
		t.Fatalf("status fallback = %v", err)
	}
	setResponse(http.StatusOK, `{}`)
	if _, _, err := cache.accessToken(context.Background(), 0, reqErr); err == nil ||
		!strings.Contains(err.Error(), "no access_token") {
		t.Fatalf("missing access_token = %v", err)
	}
	reqBadURL := reqErr
	reqBadURL.tokenURL = "://bad-url"
	if _, _, err := cache.accessToken(context.Background(), 0, reqBadURL); err == nil ||
		!strings.Contains(err.Error(), "invalid token URL") {
		t.Fatalf("invalid token URL = %v", err)
	}

	setResponse(http.StatusOK, `{"access_token":"opaque-tok","expires_in":120}`)
	exReq := exchangeRequest{
		inmate:      "cursor",
		profile:     "default",
		variable:    "KEY",
		exchangeURL: server.URL + "/exchange",
		credential:  "cred-1",
	}
	tok, err = cache.exchangeBearerToken(context.Background(), 0, exReq)
	if err != nil || tok != "opaque-tok" {
		t.Fatalf("exchange snake_case = (%q, %v)", tok, err)
	}
	exReq2 := exReq
	exReq2.credential = "cred-2"
	setResponse(http.StatusOK, `{"accessToken":"non-jwt-no-exp"}`)
	tok, err = cache.exchangeBearerToken(context.Background(), 0, exReq2)
	if err != nil || tok != "non-jwt-no-exp" {
		t.Fatalf("exchange non-jwt = (%q, %v)", tok, err)
	}
	exReqErr := exReq
	exReqErr.credential = "cred-err"
	setResponse(http.StatusForbidden,
		`{"error":"forbidden","error_description":"revoked"}`)
	if _, err := cache.exchangeBearerToken(context.Background(), 0, exReqErr); err == nil ||
		err.Error() != "forbidden: revoked" {
		t.Fatalf("exchange error+desc = %v", err)
	}
	setResponse(http.StatusOK, `{}`)
	if _, err := cache.exchangeBearerToken(context.Background(), 0, exReqErr); err == nil ||
		!strings.Contains(err.Error(), "no accessToken") {
		t.Fatalf("exchange missing token = %v", err)
	}
}

func TestJWTExpiryEdgeCases(t *testing.T) {
	want := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	valid := makeTestJWT(want, "sub")
	if got, ok := jwtExpiry(valid); !ok || !got.Equal(want) {
		t.Fatalf("jwtExpiry(valid) = (%v, %v), want %v", got, ok, want)
	}
	paddedPayload := base64.URLEncoding.EncodeToString(
		[]byte(fmt.Sprintf(`{"exp":%d}`, want.Unix())))
	if got, ok := jwtExpiry("hdr." + paddedPayload + ".sig"); !ok || !got.Equal(want) {
		t.Fatalf("jwtExpiry(padded) = (%v, %v), want %v", got, ok, want)
	}
	for _, bad := range []string{
		"only-two.parts",
		"hdr.!!!bad-base64!!!.sig",
		"hdr." + base64.RawURLEncoding.EncodeToString([]byte(`not-json`)) + ".sig",
		"hdr." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":0}`)) + ".sig",
		"hdr." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":-5}`)) + ".sig",
		"hdr." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":0.5}`)) + ".sig",
		"hdr." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1e20}`)) + ".sig",
		"hdr." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":9223372036854775808}`)) + ".sig",
		"hdr." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":9223372036854774784}`)) + ".sig",
	} {
		if got, ok := jwtExpiry(bad); ok {
			t.Fatalf("jwtExpiry(%q) = (%v, true), want false", bad, got)
		}
	}
}

func TestOAuthLifetimeCapsOverflow(t *testing.T) {
	if _, ok := oauthLifetime(0); ok {
		t.Fatal("oauthLifetime(0) = true, want false")
	}
	if _, ok := oauthLifetime(-5); ok {
		t.Fatal("oauthLifetime(-5) = true, want false")
	}
	wantMax := time.Duration(oauthMaxLifetimeSeconds) * time.Second
	for _, seconds := range []int64{oauthMaxLifetimeSeconds + 1, math.MaxInt64} {
		got, ok := oauthLifetime(seconds)
		if !ok || got != wantMax || got <= 0 {
			t.Fatalf("oauthLifetime(%d) = (%v, %v), want (%v, true)",
				seconds, got, ok, wantMax)
		}
	}
}

func TestOAuthCachePrunesAtSizeThreshold(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	cache := newOAuthCache(nil, nil, func() time.Time { return now })
	cache.pruneThreshold = 4

	e0, _ := cache.entryFor("empty", 0)
	cache.releaseEntry(e0)
	e1, _ := cache.entryFor("expired", 0)
	e1.mutex.Lock()
	cache.commit("expired", e1, 0, "old", now.Add(-time.Minute), "")
	e1.mutex.Unlock()
	cache.releaseEntry(e1)
	e2, _ := cache.entryFor("live-soon", 0)
	e2.mutex.Lock()
	cache.commit("live-soon", e2, 0, "t2", now.Add(10*time.Minute), "")
	e2.mutex.Unlock()
	cache.releaseEntry(e2)
	e3, _ := cache.entryFor("live-later", 0)
	e3.mutex.Lock()
	cache.commit("live-later", e3, 0, "t3", now.Add(20*time.Minute), "")
	e3.mutex.Unlock()
	cache.releaseEntry(e3)

	fresh, err := cache.entryFor("fresh", 0)
	if err != nil {
		t.Fatal(err)
	}
	cache.releaseEntry(fresh)
	cache.mutex.Lock()
	_, hasEmpty := cache.entries["empty"]
	_, hasExpired := cache.entries["expired"]
	_, hasLiveSoon := cache.entries["live-soon"]
	_, hasLiveLater := cache.entries["live-later"]
	cache.mutex.Unlock()
	if hasEmpty || hasExpired {
		t.Fatalf("empty=%v expired=%v, want both pruned", hasEmpty, hasExpired)
	}
	if !hasLiveSoon || !hasLiveLater {
		t.Fatalf("live-soon=%v live-later=%v, want both kept",
			hasLiveSoon, hasLiveLater)
	}

	for i := 0; i < 4; i++ {
		key := "live-" + strconv.Itoa(i)
		entry, err := cache.entryFor(key, 0)
		if err != nil {
			t.Fatal(err)
		}
		entry.mutex.Lock()
		cache.commit(key, entry, 0, "tok", now.Add(time.Duration(30+i)*time.Minute), "")
		entry.mutex.Unlock()
		cache.releaseEntry(entry)
	}
	cache.mutex.Lock()
	count := len(cache.entries)
	_, stillHasSoon := cache.entries["live-soon"]
	cache.mutex.Unlock()
	if count > cache.pruneThreshold {
		t.Fatalf("cache size = %d, want <= %d", count, cache.pruneThreshold)
	}
	if stillHasSoon {
		t.Fatal("earliest-expiring entry live-soon was not evicted")
	}
}

func TestOAuthCacheSkipsActiveEntriesDuringPrune(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	cache := newOAuthCache(nil, nil, func() time.Time { return now })
	cache.pruneThreshold = 2

	activeEmpty, err := cache.entryFor("active-empty", 0)
	if err != nil {
		t.Fatal(err)
	}
	activeLive, err := cache.entryFor("active-live", 0)
	if err != nil {
		t.Fatal(err)
	}
	activeLive.mutex.Lock()
	cache.commit("active-live", activeLive, 0, "tok", now.Add(5*time.Minute), "")
	activeLive.mutex.Unlock()

	stale, err := cache.entryFor("stale", 0)
	if err != nil {
		t.Fatal(err)
	}
	cache.releaseEntry(stale)

	trigger, err := cache.entryFor("trigger", 0)
	if err != nil {
		t.Fatal(err)
	}
	cache.releaseEntry(trigger)

	cache.mutex.Lock()
	_, hasActiveEmpty := cache.entries["active-empty"]
	_, hasActiveLive := cache.entries["active-live"]
	_, hasStale := cache.entries["stale"]
	cache.mutex.Unlock()
	if !hasActiveEmpty || !hasActiveLive {
		t.Fatalf("active entries evicted: empty=%v live=%v",
			hasActiveEmpty, hasActiveLive)
	}
	if hasStale {
		t.Fatal("inactive empty entry was not pruned")
	}

	cache.releaseEntry(activeEmpty)
	cache.releaseEntry(activeLive)

	after, err := cache.entryFor("after", 0)
	if err != nil {
		t.Fatal(err)
	}
	cache.releaseEntry(after)
	cache.mutex.Lock()
	_, stillHasActiveEmpty := cache.entries["active-empty"]
	cache.mutex.Unlock()
	if stillHasActiveEmpty {
		t.Fatal("released empty entry was not pruned")
	}
}

func TestOAuthCacheConcurrentFetchAndPrune(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	cache := newOAuthCache(nil, nil, func() time.Time { return now })
	cache.pruneThreshold = 2

	var group sync.WaitGroup
	for worker := range 12 {
		group.Add(1)
		go func(id int) {
			defer group.Done()
			for round := range 20 {
				key := fmt.Sprintf("key-%d", (id+round)%5)
				tok, _, err := cache.fetchCachedToken(
					context.Background(), 0, key,
					func(context.Context) (tokenExchangeResult, error) {
						return tokenExchangeResult{
							accessToken: "tok-" + key,
							expiresAt:   now.Add(10 * time.Minute),
						}, nil
					})
				if err != nil || tok != "tok-"+key {
					t.Errorf("fetchCachedToken(%s) = (%q, %v)", key, tok, err)
				}
			}
		}(worker)
	}
	group.Wait()
}
