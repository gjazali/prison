package broker

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	if err := b.unlockVault(testPassphrase); err != nil {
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
		_, _, refusal, ok := b.chooseInmateCredential(context.Background(), nil, "agy", specs)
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
	b.lockVault()
	close(release)

	got := <-done
	if got.ok {
		t.Fatal("chooseInmateCredential succeeded after lockVault, want refusal")
	}
	if !strings.Contains(got.refusal, "vault is locked") {
		t.Fatalf("refusal = %q, want locked-vault message", got.refusal)
	}
	b.oauth.mutex.Lock()
	entries := len(b.oauth.entries)
	b.oauth.mutex.Unlock()
	if entries != 0 {
		t.Fatalf("oauth cache has %d entries after lockVault, want 0", entries)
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
	if err := b.unlockVault(testPassphrase); err != nil {
		t.Fatal(err)
	}
	_, generation := b.currentVaultWithGeneration()
	b.lockVault()

	_, _, err = b.oauth.accessToken(context.Background(), generation, oauthRequest{
		inmate:       "agy",
		profile:      vault.DefaultInmateProfile,
		variable:     "OAUTH_REFRESH",
		tokenURL:     server.URL + "/token",
		refreshToken: "rt-1",
	})
	if !errors.Is(err, errVaultChanged) {
		t.Fatalf("accessToken err = %v, want errVaultChanged", err)
	}
	_, err = b.oauth.exchangeBearerToken(context.Background(), generation, exchangeRequest{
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
	b.oauth.mutex.Lock()
	entries := len(b.oauth.entries)
	b.oauth.mutex.Unlock()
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
	defer b.lockVault()
	if err := b.unlockVault(testPassphrase); err != nil {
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
		_, _, _, ok := b.chooseInmateCredential(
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
	if err := b.reloadVault(); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	if <-done {
		t.Fatal("chooseInmateCredential succeeded after reloadVault, want refusal")
	}
	b.oauth.mutex.Lock()
	entries := len(b.oauth.entries)
	b.oauth.mutex.Unlock()
	if entries != 0 {
		t.Fatalf("oauth cache has %d entries after reloadVault, want 0", entries)
	}
}
