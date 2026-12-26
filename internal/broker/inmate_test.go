package broker

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/protocol"
	"prison/internal/state"
	"prison/internal/vault"
)

func TestInmateProxy(t *testing.T) {
	recorder := &upstreamRecorder{}
	var upstream *httptest.Server
	h := newHarness(t, func(h *harness, options *Options) {
		upstream = h.newTLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			recorder.record(r)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"msg","usage":{"input_tokens":12,"output_tokens":34}}`)
		}))
		profile := &state.Profile{
			Inmates: []state.InmateRoute{{
				Name:       "claude",
				Upstream:   hostPort(upstream),
				PathPrefix: "/v1/",
				Credentials: []state.CredentialSpec{
					{Variable: "ANTHROPIC_API_KEY", Header: "x-api-key"},
				},
			}},
		}
		if err := h.project.SaveProfile(profile); err != nil {
			t.Fatal(err)
		}
	})
	client := h.tunnelClient(protocol.InmateHost("claude"))
	ctx := context.Background()

	response, err := h.tunnelClient(protocol.InmateHost("codex")).Get("http://x/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, response, http.StatusNotFound,
		"the codex inmate is not enabled for this project")

	response, err = client.Get("http://x/other")
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, response, http.StatusNotFound, "path is not proxied")

	response, err = client.Get("http://x/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, response, http.StatusServiceUnavailable,
		"no credential for the claude inmate. Run `prison secret init`, "+
			"then `prison inmate auth set claude`")

	h.createVault()
	response, err = client.Get("http://x/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, response, http.StatusServiceUnavailable,
		"the vault is locked. Run `prison secret unlock`")

	h.unlock()
	response, err = client.Get("http://x/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, response, http.StatusServiceUnavailable,
		"no credential for the claude inmate. Run `prison inmate auth set claude`")

	h.putInmateCredentials(&vault.InmateCredential{
		Inmate:   "claude",
		Variable: "ANTHROPIC_API_KEY",
		Value:    "sk-real-key",
	})
	request, _ := http.NewRequest(http.MethodPost, "http://x/v1/messages",
		strings.NewReader(`{"model":"claude-test-1","messages":[]}`))
	request.Header.Set("x-api-key", "placeholder-from-the-box")
	request.Header.Set("Authorization", "Bearer smuggled")
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || !strings.Contains(string(body), "msg") {
		t.Fatalf("status %d body %q", response.StatusCode, body)
	}
	if got := recorder.header("x-api-key"); got != "sk-real-key" {
		t.Fatalf("upstream x-api-key = %q", got)
	}
	if got := recorder.header("Authorization"); got != "" {
		t.Fatalf("upstream Authorization = %q, want dropped", got)
	}
	entry := h.waitForEntry(brokerlog.KindInmate, func(entry brokerlog.Entry) bool {
		return entry.Status == 200 && entry.Inmate == "claude"
	})
	if entry.Model != "claude-test-1" ||
		entry.InputTokens == nil || *entry.InputTokens != 12 ||
		entry.OutputTokens == nil || *entry.OutputTokens != 34 ||
		entry.Path != "/v1/messages" {
		t.Fatalf("entry = %+v", entry)
	}
	status, err := h.client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.InmateCredentials) != 1 ||
		status.InmateCredentials[0].Inmate != "claude" ||
		status.InmateCredentials[0].Profile != vault.DefaultInmateProfile ||
		status.InmateCredentials[0].Variable != "ANTHROPIC_API_KEY" {
		t.Fatalf("InmateCredentials = %+v", status.InmateCredentials)
	}
}

func TestInmateProfileOverrideFailsClosed(t *testing.T) {
	recorder := &upstreamRecorder{}
	h := newHarness(t, func(h *harness, options *Options) {
		upstream := h.newTLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			recorder.record(r)
			io.WriteString(w, "ok")
		}))
		profile := &state.Profile{
			Inmates: []state.InmateRoute{{
				Name:       "claude-code",
				Upstream:   hostPort(upstream),
				PathPrefix: "/v1/",
				Credentials: []state.CredentialSpec{
					{Variable: "ANTHROPIC_API_KEY", Header: "x-api-key"},
					{Variable: "CLAUDE_CODE_OAUTH_TOKEN", Header: "Authorization", Prefix: "Bearer "},
				},
			}},
		}
		if err := h.project.SaveProfile(profile); err != nil {
			t.Fatal(err)
		}
		h.putInmateCredentials(
			&vault.InmateCredential{
				Inmate:   "claude-code",
				Profile:  vault.DefaultInmateProfile,
				Variable: "CLAUDE_CODE_OAUTH_TOKEN",
				Value:    "personal-oauth",
			},
			&vault.InmateCredential{
				Inmate:   "claude-code",
				Profile:  "work",
				Variable: "ANTHROPIC_API_KEY",
				Value:    "sk-work-key",
			},
		)
	})
	h.unlock()
	client := h.tunnelClient(protocol.InmateHost("claude-code"))

	response, err := client.Get("http://x/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 || recorder.header("Authorization") != "Bearer personal-oauth" {
		t.Fatalf("default: status=%d auth=%q", response.StatusCode, recorder.header("Authorization"))
	}

	if err := h.project.SetInmateAuthProfile("claude-code", "work"); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	response, err = client.Get("http://x/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 || recorder.header("x-api-key") != "sk-work-key" {
		t.Fatalf("work: status=%d x-api-key=%q", response.StatusCode, recorder.header("x-api-key"))
	}

	opened, err := vault.Open(h.root.VaultFile(), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := opened.DeleteInmateProfileCredentials("claude-code", "work"); err != nil {
		t.Fatal(err)
	}
	opened.Lock()

	response, err = client.Get("http://x/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, response, http.StatusServiceUnavailable,
		`no credential for the claude-code inmate in profile "work". `+
			"Run `prison inmate auth set claude-code --profile work`")

	if err := h.project.SetInmateAuthProfile("claude-code", "default"); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	response, err = client.Get("http://x/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 || recorder.header("Authorization") != "Bearer personal-oauth" {
		t.Fatalf("reverted: status=%d auth=%q", response.StatusCode, recorder.header("Authorization"))
	}
}

func TestInmateSSEStreams(t *testing.T) {
	release := make(chan struct{})
	h := newHarness(t, func(h *harness, options *Options) {
		upstream := h.newTLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			io.WriteString(w, "data: one\n\n")
			flusher.Flush()
			<-release
			io.WriteString(w, "data: {\"output_tokens\": 5}\n\n")
			flusher.Flush()
		}))
		profile := &state.Profile{Inmates: []state.InmateRoute{{
			Name: "claude", Upstream: hostPort(upstream), PathPrefix: "/",
			Credentials: []state.CredentialSpec{{Variable: "KEY", Header: "x-api-key"}},
		}}}
		if err := h.project.SaveProfile(profile); err != nil {
			t.Fatal(err)
		}
		h.putInmateCredentials(&vault.InmateCredential{
			Inmate: "claude", Variable: "KEY", Value: "k",
		})
	})
	h.unlock()
	response, err := h.tunnelClient(protocol.InmateHost("claude")).Get("http://x/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	first, err := reader.ReadString('\n')
	if err != nil || first != "data: one\n" {
		t.Fatalf("first line = %q, err = %v", first, err)
	}
	close(release)
	reader.ReadString('\n')
	second, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(second, "data: {") {
		t.Fatalf("second line = %q, err = %v", second, err)
	}
	entry := h.waitForEntry(brokerlog.KindInmate, func(entry brokerlog.Entry) bool {
		return entry.Path == "/stream" && entry.Status == 200
	})
	if entry.OutputTokens == nil || *entry.OutputTokens != 5 {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestInmateProxyH2CAndHTTP2Upstream(t *testing.T) {
	var upstreamProto int
	var upstreamAuth string
	h := newHarness(t, func(h *harness, options *Options) {
		upstream := h.newHTTP2TLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamProto = r.ProtoMajor
			upstreamAuth = r.Header.Get("Authorization")
			w.Header().Add("Trailer", "X-Done")
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, "h2-ok")
			w.Header().Set("X-Done", "yes")
		}))
		profile := &state.Profile{
			Inmates: []state.InmateRoute{{
				Name:       "claude",
				Upstream:   hostPort(upstream),
				PathPrefix: "/v1/",
				Credentials: []state.CredentialSpec{
					{Variable: "TOKEN", Header: "Authorization", Prefix: "Bearer "},
				},
			}},
		}
		if err := h.project.SaveProfile(profile); err != nil {
			t.Fatal(err)
		}
		h.putInmateCredentials(&vault.InmateCredential{
			Inmate: "claude", Variable: "TOKEN", Value: "tok-h2",
		})
	})
	h.unlock()

	var h2cOnly http.Protocols
	h2cOnly.SetUnencryptedHTTP2(true)
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Protocols: &h2cOnly,
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				response, conn := h.rawConnect(protocol.InmateHost("claude")+":80", h.token)
				defer response.Body.Close()
				if conn == nil {
					return nil, fmt.Errorf("CONNECT answered %s", response.Status)
				}
				return conn, nil
			},
		},
	}
	defer client.CloseIdleConnections()

	response, err := client.Get("http://x/v1/call")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.ProtoMajor != 2 || string(body) != "h2-ok" {
		t.Fatalf("proto=%d body=%q", response.ProtoMajor, body)
	}
	if response.Trailer.Get("X-Done") != "yes" {
		t.Fatalf("X-Done trailer = %q, want yes", response.Trailer.Get("X-Done"))
	}
	if upstreamProto != 2 || upstreamAuth != "Bearer tok-h2" {
		t.Fatalf("upstream proto=%d auth=%q", upstreamProto, upstreamAuth)
	}
}

func TestInmateInterceptTLSAndHTTP2(t *testing.T) {
	recorder := &upstreamRecorder{}
	var upstream *httptest.Server
	var upstreamProto int
	h := newHarness(t, func(h *harness, options *Options) {
		upstream = h.newHTTP2TLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamProto = r.ProtoMajor
			recorder.record(r)
			io.WriteString(w, "inmate-intercepted")
		}))
		_, port, _ := strings.Cut(hostPort(upstream), ":")
		profile := &state.Profile{
			Inmates: []state.InmateRoute{{
				Name:           "agy",
				Upstream:       "localhost:" + port,
				Intercept:      true,
				InterceptHosts: []string{"*.rep.googleapis.com"},
				PathPrefix:     "/v1internal/",
				Credentials: []state.CredentialSpec{{
					Variable: "TOKEN",
					Header:   "Authorization",
					Prefix:   "Bearer ",
				}},
			}},
		}
		if err := h.project.SaveProfile(profile); err != nil {
			t.Fatal(err)
		}
		h.putInmateCredentials(&vault.InmateCredential{
			Inmate: "agy", Variable: "TOKEN", Value: "real-inmate-token",
		})
	})
	_, port, _ := strings.Cut(hostPort(upstream), ":")
	h.unlock()

	api := h.tunnelClient(protocol.BrokerHost)
	hostsResp, err := api.Get("http://x" + protocol.PathHosts)
	if err != nil {
		t.Fatal(err)
	}
	hostsBody, _ := io.ReadAll(hostsResp.Body)
	hostsResp.Body.Close()
	if !strings.Contains(string(hostsBody), "localhost:"+port+"\n") ||
		!strings.Contains(string(hostsBody), "*.rep.googleapis.com:443\n") {
		t.Fatalf("/v1/hosts = %q", hostsBody)
	}

	certResp, err := api.Get("http://x" + protocol.PathCertificates)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := io.ReadAll(certResp.Body)
	certResp.Body.Close()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(bundle) {
		t.Fatal("bundle has no certificates")
	}

	var h2Only http.Protocols
	h2Only.SetHTTP2(true)
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(h.proxyURL()),
			TLSClientConfig: &tls.Config{RootCAs: pool},
			Protocols:       &h2Only,
		},
	}
	defer client.CloseIdleConnections()

	request, _ := http.NewRequest(http.MethodPost,
		"https://localhost:"+port+"/v1internal/generate", strings.NewReader("{}"))
	request.Header.Set("Authorization", "Bearer placeholder")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || response.ProtoMajor != 2 ||
		string(body) != "inmate-intercepted" {
		t.Fatalf("status=%d proto=%d body=%q",
			response.StatusCode, response.ProtoMajor, body)
	}
	if upstreamProto != 2 ||
		recorder.header("Authorization") != "Bearer real-inmate-token" {
		t.Fatalf("upstream proto=%d auth=%q",
			upstreamProto, recorder.header("Authorization"))
	}

	denied, err := client.Get("https://localhost:" + port + "/outside")
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, denied, http.StatusNotFound, "path is not proxied")

	entry := h.waitForEntry(brokerlog.KindInmate, func(entry brokerlog.Entry) bool {
		return entry.Outcome == "intercepted" && entry.Inmate == "agy"
	})
	if entry.Host != "localhost" || entry.Path != "/v1internal/generate" {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestInmatePlaceholderTokenEndpoint(t *testing.T) {
	h := newHarness(t, func(h *harness, options *Options) {
		profile := &state.Profile{
			Inmates: []state.InmateRoute{{
				Name:                "agy",
				PlaceholderTokenURL: "https://oauth2.test:8443/token",
				Credentials: []state.CredentialSpec{{
					Variable: "GOOGLE_OAUTH_REFRESH_TOKEN",
					Header:   "Authorization",
					Prefix:   "Bearer ",
					TokenURL: "https://oauth2.googleapis.com/token",
				}},
			}},
		}
		if err := h.project.SaveProfile(profile); err != nil {
			t.Fatal(err)
		}
		h.putInmateCredentials(&vault.InmateCredential{
			Inmate:   "agy",
			Variable: "GOOGLE_OAUTH_REFRESH_TOKEN",
			Value:    "real-rt",
		})
	})
	h.unlock()

	api := h.tunnelClient(protocol.BrokerHost)
	hostsResp, err := api.Get("http://x" + protocol.PathHosts)
	if err != nil {
		t.Fatal(err)
	}
	hostsBody, _ := io.ReadAll(hostsResp.Body)
	hostsResp.Body.Close()
	if !strings.Contains(string(hostsBody), "oauth2.test:8443\n") {
		t.Fatalf("/v1/hosts = %q", hostsBody)
	}

	certResp, err := api.Get("http://x" + protocol.PathCertificates)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := io.ReadAll(certResp.Body)
	certResp.Body.Close()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(bundle) {
		t.Fatal("bundle has no certificates")
	}

	client := h.proxiedClient(pool)
	resp, err := client.Post("https://oauth2.test:8443/token",
		"application/x-www-form-urlencoded",
		strings.NewReader("grant_type=refresh_token&refresh_token=prison-placeholder"))
	if err != nil {
		t.Fatal(err)
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 ||
		tokenResp.AccessToken != "prison-placeholder-"+h.project.ID ||
		tokenResp.TokenType != "Bearer" || tokenResp.ExpiresIn != 3600 {
		t.Fatalf("status=%d tokenResp=%+v", resp.StatusCode, tokenResp)
	}

	getResp, err := client.Get("https://oauth2.test:8443/token")
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, getResp, http.StatusMethodNotAllowed, "only POST is accepted")

	otherResp, err := client.Post("https://oauth2.test:8443/other", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, otherResp, http.StatusNotFound, "path is not proxied")

	h.waitForEntry(brokerlog.KindInmate, func(entry brokerlog.Entry) bool {
		return entry.Outcome == "placeholder-token" && entry.Inmate == "agy"
	})
}

func TestInmateInBoxLoginDisablesBrokerRouteAndIntercept(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)
	_, port, _ := strings.Cut(hostPort(upstream), ":")

	h := newHarness(t, func(h *harness, options *Options) {
		h.createVault()
		h.putInmateCredentials(&vault.InmateCredential{
			Inmate: "agy", Profile: vault.DefaultInmateProfile,
			Variable: "GEMINI_API_KEY", Value: "secret-gemini-key",
		})
		if err := h.project.SaveProfile(&state.Profile{
			Inmates: []state.InmateRoute{{
				Name:       "agy",
				Upstream:   "localhost:" + port,
				Intercept:  true,
				PathPrefix: "/",
				Credentials: []state.CredentialSpec{{
					Variable: "GEMINI_API_KEY",
					Header:   "x-goog-api-key",
				}},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.project.SetInmateAuthProfile("agy", vault.InBoxInmateProfile); err != nil {
			t.Fatal(err)
		}
	})
	h.unlock()

	api := h.tunnelClient(protocol.BrokerHost)
	hostsResponse, err := api.Get("http://x" + protocol.PathHosts)
	if err != nil {
		t.Fatal(err)
	}
	hosts, _ := io.ReadAll(hostsResponse.Body)
	hostsResponse.Body.Close()
	if strings.Contains(string(hosts), "localhost:"+port) {
		t.Fatalf("/v1/hosts still contains intercepted host: %q", hosts)
	}

	client := h.tunnelClient(protocol.InmateHost("agy"))
	response, err := client.Get("http://x/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, response, http.StatusServiceUnavailable, "the agy inmate uses in-box login")
}
