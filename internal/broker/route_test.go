package broker

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/protocol"
	"prison/internal/vault"
)

func TestRouteRules(t *testing.T) {
	recorder := &upstreamRecorder{}
	h := newHarness(t, func(h *harness, options *Options) {
		upstream := h.newTLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			recorder.record(r)
			io.WriteString(w, "routed")
		}))
		h.createVault(
			routeSecret("api", hostPort(upstream), vault.RouteSpec{
				PathPrefix: "/v1/", Header: "Authorization", Prefix: "Bearer ",
				Methods: []string{"GET", "POST"}, RateLimit: 2,
			}),
			routeSecret("gated", hostPort(upstream), vault.RouteSpec{}),
			routeSecret("other", hostPort(upstream), vault.RouteSpec{}),
		)
		h.grant("api", "gated")
	})
	api := h.tunnelClient(protocol.RouteHost("api"))
	missing := `no route "api" for this project. ` +
		"Run `prison secret grant api`"

	response, err := api.Get("http://x/v1/thing")
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, response, http.StatusNotFound, missing)

	h.unlock()
	response, _ = api.Get("http://x/outside")
	expectRefusal(t, response, http.StatusNotFound,
		"the api route only forwards /v1/")

	request, _ := http.NewRequest(http.MethodDelete, "http://x/v1/thing", nil)
	response, _ = api.Do(request)
	expectRefusal(t, response, http.StatusMethodNotAllowed, "the api route allows GET, POST")
	if got := response.Header.Get("Allow"); got != "GET, POST" {
		t.Fatalf("Allow = %q", got)
	}

	for attempt := 0; attempt < 2; attempt++ {
		request, _ := http.NewRequest(http.MethodGet, "http://x/v1/thing?x=1", nil)
		request.Header.Set("Authorization", "Bearer from-the-box")
		response, err = api.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != 200 || string(body) != "routed" {
			t.Fatalf("attempt %d: status %d body %q", attempt, response.StatusCode, body)
		}
	}
	if got := recorder.header("Authorization"); got != "Bearer s3cret-api" {
		t.Fatalf("upstream Authorization = %q", got)
	}
	if recorder.path != "/v1/thing?x=1" {
		t.Fatalf("upstream path = %q", recorder.path)
	}
	response, _ = api.Get("http://x/v1/thing")
	expectRefusal(t, response, http.StatusTooManyRequests, "the api route allows 2 requests a minute")

	response, _ = h.tunnelClient(protocol.RouteHost("other")).Get("http://x/")
	expectRefusal(t, response, http.StatusNotFound,
		`no route "other" for this project. `+
			"Run `prison secret grant other`")

	response, _ = h.tunnelClient(protocol.RouteHost("gated")).Get("http://x/some/path")
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("gated status = %d, want 200", response.StatusCode)
	}

	entry := h.waitForEntry(brokerlog.KindRoute, func(entry brokerlog.Entry) bool {
		return entry.Outcome == "named" && entry.Secret == "api"
	})
	if entry.Method != http.MethodGet || entry.Path != "/v1/thing" || entry.Status != 200 {
		t.Fatalf("entry = %+v", entry)
	}
	h.waitForEntry(brokerlog.KindRoute, func(entry brokerlog.Entry) bool {
		return entry.Outcome == "refused" && entry.Status == http.StatusTooManyRequests
	})
}

func TestInterceptRoute(t *testing.T) {
	recorder := &upstreamRecorder{}
	var upstream *httptest.Server
	h := newHarness(t, func(h *harness, options *Options) {
		upstream = h.newTLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			recorder.record(r)
			io.WriteString(w, "intercepted ok")
		}))
		_, port, _ := strings.Cut(hostPort(upstream), ":")
		h.createVault(routeSecret("gh", "localhost:"+port, vault.RouteSpec{
			Header: "Authorization", Prefix: "token ", Intercept: true,
		}))
		h.grant("gh")
	})
	_, port, _ := strings.Cut(hostPort(upstream), ":")
	h.unlock()

	api := h.tunnelClient(protocol.BrokerHost)
	response, err := api.Get("http://x" + protocol.PathHosts)
	if err != nil {
		t.Fatal(err)
	}
	hosts, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if !strings.Contains(string(hosts), "localhost:"+port+"\n") {
		t.Fatalf("/v1/hosts = %q", hosts)
	}
	response, err = api.Get("http://x" + protocol.PathCertificates)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.Header.Get("Content-Type") != "application/x-pem-file" || len(bundle) == 0 {
		t.Fatalf("certificates: type %q, %d bytes", response.Header.Get("Content-Type"), len(bundle))
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(bundle) {
		t.Fatal("bundle has no certificate")
	}
	client := h.proxiedClient(pool)
	request, _ := http.NewRequest(http.MethodGet, "https://localhost:"+port+"/repo", nil)
	request.Header.Set("Authorization", "token from-the-box")
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || string(body) != "intercepted ok" {
		t.Fatalf("status %d body %q", response.StatusCode, body)
	}
	if got := recorder.header("Authorization"); got != "token s3cret-gh" {
		t.Fatalf("upstream Authorization = %q", got)
	}
	entry := h.waitForEntry(brokerlog.KindRoute, func(entry brokerlog.Entry) bool {
		return entry.Outcome == "intercepted"
	})
	if entry.Secret != "gh" || entry.Host != "localhost" || entry.Path != "/repo" {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestInterceptRouteHTTP2AndTrailers(t *testing.T) {
	var upstream *httptest.Server
	var mu sync.Mutex
	var upstreamProtos []int
	var upstreamTE string
	var upstreamAuth string

	h := newHarness(t, func(h *harness, options *Options) {
		upstream = h.newHTTP2TLSUpstream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			upstreamProtos = append(upstreamProtos, r.ProtoMajor)
			upstreamTE = r.Header.Get("Te")
			upstreamAuth = r.Header.Get("Authorization")
			mu.Unlock()

			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Add("Trailer", "Grpc-Status")
			w.Header().Add("Trailer", "Grpc-Message")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			io.WriteString(w, "chunk-1:")
			flusher.Flush()
			io.WriteString(w, r.URL.Path)
			w.Header().Set("Grpc-Status", "0")
			w.Header().Set("Grpc-Message", "ok")
		}))
		_, port, _ := strings.Cut(hostPort(upstream), ":")
		h.createVault(routeSecret("grpc", "localhost:"+port, vault.RouteSpec{
			Header: "Authorization", Prefix: "Bearer ", Intercept: true,
		}))
		h.grant("grpc")
	})
	_, port, _ := strings.Cut(hostPort(upstream), ":")
	h.unlock()

	api := h.tunnelClient(protocol.BrokerHost)
	certResp, err := api.Get("http://x" + protocol.PathCertificates)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := io.ReadAll(certResp.Body)
	certResp.Body.Close()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(bundle) {
		t.Fatal("bundle has no certificate")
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

	var group sync.WaitGroup
	errs := make(chan error, 4)
	for index := 0; index < 4; index++ {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			path := fmt.Sprintf("/service.Method/%d", i)
			request, _ := http.NewRequest(http.MethodPost, "https://localhost:"+port+path,
				strings.NewReader("payload"))
			request.Header.Set("Te", "trailers")
			request.Header.Set("Authorization", "Bearer placeholder")
			response, err := client.Do(request)
			if err != nil {
				errs <- err
				return
			}
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil {
				errs <- err
				return
			}
			if response.ProtoMajor != 2 {
				errs <- fmt.Errorf("client proto = %d, want 2", response.ProtoMajor)
				return
			}
			if string(body) != "chunk-1:"+path {
				errs <- fmt.Errorf("body = %q, want %q", body, "chunk-1:"+path)
				return
			}
			if got := response.Trailer.Get("Grpc-Status"); got != "0" {
				errs <- fmt.Errorf("Grpc-Status trailer = %q, want 0", got)
				return
			}
			if got := response.Trailer.Get("Grpc-Message"); got != "ok" {
				errs <- fmt.Errorf("Grpc-Message trailer = %q, want ok", got)
				return
			}
		}(index)
	}
	group.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(upstreamProtos) != 4 {
		t.Fatalf("upstream requests = %d, want 4", len(upstreamProtos))
	}
	for _, proto := range upstreamProtos {
		if proto != 2 {
			t.Fatalf("upstream proto = %d, want 2", proto)
		}
	}
	if upstreamTE != "trailers" {
		t.Fatalf("upstream Te = %q, want trailers", upstreamTE)
	}
	if upstreamAuth != "Bearer s3cret-grpc" {
		t.Fatalf("upstream Authorization = %q, want Bearer s3cret-grpc", upstreamAuth)
	}
}

func TestHasPathPrefixEnforcesSegmentBoundaries(t *testing.T) {
	cases := []struct {
		path   string
		prefix string
		want   bool
	}{
		{"/", "/", true},
		{"/v1", "/", true},
		{"/v1", "/v1", true},
		{"/v1/", "/v1", true},
		{"/v1/messages", "/v1", true},
		{"/v10", "/v1", false},
		{"/v1-other/messages", "/v1", false},
		{"/v1/messages", "/v1/", true},
		{"/v1", "/v1/", false},
		{"/v10/messages", "/v1/", false},
	}
	for _, tc := range cases {
		if got := hasPathPrefix(tc.path, tc.prefix); got != tc.want {
			t.Errorf("hasPathPrefix(%q, %q) = %v, want %v", tc.path, tc.prefix, got, tc.want)
		}
	}
}
