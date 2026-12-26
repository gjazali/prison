package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUsageScannerAcrossChunks(t *testing.T) {
	scanner := &UsageScanner{}
	scanner.Feed([]byte(`{"usage":{"input_tokens": 10,"output_to`))
	scanner.Feed([]byte(`kens":7}}`))
	scanner.Feed([]byte(`data: {"usage":{"output_tokens":99}}`))
	if scanner.InputTokens == nil || *scanner.InputTokens != 10 {
		t.Fatalf("InputTokens = %v", scanner.InputTokens)
	}
	if scanner.OutputTokens == nil || *scanner.OutputTokens != 99 {
		t.Fatalf("OutputTokens = %v", scanner.OutputTokens)
	}
	if got := ModelFromPreview([]byte(`{"model" : "claude-x", "model":"other"}`)); got != "claude-x" {
		t.Fatalf("ModelFromPreview = %q", got)
	}
}

func TestDropHopByHopHeaders(t *testing.T) {
	header := http.Header{}
	header.Set("Connection", "keep-alive, X-Custom")
	header.Set("X-Custom", "1")
	header.Set("Keep-Alive", "timeout=5")
	header.Set("Transfer-Encoding", "chunked")
	header.Set("X-Api-Key", "k")
	header.Set("Accept", "*/*")
	DropHopByHopHeaders(header, false)
	for _, name := range []string{"Connection", "X-Custom", "Keep-Alive", "Transfer-Encoding"} {
		if header.Get(name) != "" {
			t.Fatalf("DropHopByHopHeaders kept %s", name)
		}
	}
	if header.Get("Accept") != "*/*" || header.Get("X-Api-Key") != "k" {
		t.Fatal("an end-to-end header was dropped")
	}
	header.Set("X-Goog-Api-Key", "k")
	DropCredentialHeaders(header)
	for _, name := range []string{"X-Api-Key", "X-Goog-Api-Key"} {
		if header.Get(name) != "" {
			t.Fatalf("DropCredentialHeaders kept %s", name)
		}
	}

	upgrade := http.Header{}
	upgrade.Set("Connection", "Upgrade")
	upgrade.Set("Upgrade", "websocket")
	if !IsUpgradeRequest(upgrade) {
		t.Fatal("IsUpgradeRequest = false")
	}
	DropHopByHopHeaders(upgrade, true)
	if upgrade.Get("Upgrade") != "websocket" || upgrade.Get("Connection") != "Upgrade" {
		t.Fatalf("upgrade headers dropped: %v", upgrade)
	}

	grpc := http.Header{}
	grpc.Set("Te", "trailers")
	DropHopByHopHeaders(grpc, false)
	if got := grpc.Get("Te"); got != "trailers" {
		t.Fatalf("Te = %q, want trailers", got)
	}

	otherTE := http.Header{}
	otherTE.Set("Te", "gzip")
	DropHopByHopHeaders(otherTE, false)
	if got := otherTE.Get("Te"); got != "" {
		t.Fatalf("Te = %q, want empty", got)
	}
}

func TestPreviewCaptureConcurrentAccess(t *testing.T) {
	capture := &previewCapture{limit: ModelPreviewBytes}
	var group sync.WaitGroup
	group.Add(2)
	go func() {
		defer group.Done()
		chunk := []byte(`{"model":"claude-x"}`)
		for range 200 {
			capture.observe(chunk)
		}
	}()
	go func() {
		defer group.Done()
		for range 200 {
			_ = ModelFromPreview(capture.snapshot())
		}
	}()
	group.Wait()
	if got := ModelFromPreview(capture.snapshot()); got != "claude-x" {
		t.Fatalf("ModelFromPreview = %q, want claude-x", got)
	}
}

func TestUpstreamProxyForbiddenDistinguishesUpstream403(t *testing.T) {
	upstreamServer := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "upstream denied", http.StatusForbidden)
		}))
	defer upstreamServer.Close()

	var upstreamResult Result
	proxy := NewUpstreamProxy(NewTransportWithDialer(time.Second, nil, nil),
		Upstream{
			Scheme: "http",
			Host:   strings.TrimPrefix(upstreamServer.URL, "http://"),
		}, func(result Result) {
			upstreamResult = result
		})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	proxy.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", recorder.Code)
	}
	if upstreamResult.Status != http.StatusForbidden || upstreamResult.Forbidden {
		t.Fatalf("upstream 403 result = %+v, want Status=403 Forbidden=false",
			upstreamResult)
	}

	var dialResult Result
	blockedTransport := NewTransportWithDialer(time.Second, nil,
		func(ctx context.Context, network, address string) (net.Conn, error) {
			return nil, ErrForbidden
		})
	blockedProxy := NewUpstreamProxy(blockedTransport, Upstream{
		Scheme: "http",
		Host:   "example.com:80",
	}, func(result Result) {
		dialResult = result
	})
	blockedRecorder := httptest.NewRecorder()
	blockedRequest := httptest.NewRequest(
		http.MethodGet, "http://example.com/", nil)
	blockedProxy.ServeHTTP(blockedRecorder, blockedRequest)
	if blockedRecorder.Code != http.StatusForbidden {
		t.Fatalf("blocked status = %d, want 403", blockedRecorder.Code)
	}
	if !dialResult.Forbidden || dialResult.Status != http.StatusForbidden {
		t.Fatalf("dial forbidden result = %+v, want Status=403 Forbidden=true",
			dialResult)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestUpstreamProxyEarlyErrorWhileStreamingBody(t *testing.T) {
	payload := strings.Repeat(`{"model":"claude-x"}`, 256)
	var group sync.WaitGroup
	started := make(chan struct{})
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		group.Add(1)
		go func() {
			defer group.Done()
			close(started)
			buffer := make([]byte, 32)
			for {
				if _, err := r.Body.Read(buffer); err != nil {
					return
				}
			}
		}()
		<-started
		return nil, errors.New("upstream reset")
	})

	done := make(chan Result, 1)
	proxy := NewUpstreamProxy(transport, Upstream{
		Scheme:    "http",
		Host:      "example.com:80",
		ScanUsage: true,
	}, func(result Result) {
		done <- result
	})
	request := httptest.NewRequest(
		http.MethodPost, "http://example.com/", strings.NewReader(payload))
	proxy.ServeHTTP(httptest.NewRecorder(), request)
	result := <-done
	group.Wait()
	if result.Status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", result.Status)
	}
}

func TestUpstreamHostHeader(t *testing.T) {
	cases := []struct {
		upstream Upstream
		want     string
	}{
		{
			Upstream{Scheme: "https", Host: "api.example.com:443"},
			"api.example.com",
		},
		{
			Upstream{Scheme: "https", Host: "api.example.com:8443"},
			"api.example.com:8443",
		},
		{
			Upstream{Scheme: "http", Host: "api.example.com:80"},
			"api.example.com",
		},
		{
			Upstream{Scheme: "http", Host: "api.example.com:8080"},
			"api.example.com:8080",
		},
		{
			Upstream{Scheme: "https", Host: "api.example.com"},
			"api.example.com",
		},
		{
			Upstream{Scheme: "https", Host: "[::1]:443"},
			"[::1]",
		},
		{
			Upstream{Scheme: "https", Host: "[::1]:8443"},
			"[::1]:8443",
		},
	}
	for _, tc := range cases {
		if got := tc.upstream.HostHeader(); got != tc.want {
			t.Errorf("HostHeader(%+v) = %q, want %q", tc.upstream, got, tc.want)
		}
	}
}

func TestUpstreamProxyScanUsageOptIn(t *testing.T) {
	responseBody := `{"usage":{"input_tokens":11,"output_tokens":22}}`
	requestBody := `{"model":"claude-test","prompt":"hi"}`
	upstreamServer := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(responseBody))
		}))
	defer upstreamServer.Close()
	host := strings.TrimPrefix(upstreamServer.URL, "http://")
	transport := NewTransportWithDialer(time.Second, nil, nil)
	defer transport.CloseIdleConnections()

	var withoutScan Result
	proxyNoScan := NewUpstreamProxy(transport, Upstream{
		Scheme:    "http",
		Host:      host,
		ScanUsage: false,
	}, func(result Result) {
		withoutScan = result
	})
	req := httptest.NewRequest(
		http.MethodPost, "http://example.com/", strings.NewReader(requestBody))
	rec := httptest.NewRecorder()
	proxyNoScan.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("no-scan status = %d, want 200", rec.Code)
	}
	if withoutScan.Model != "" || withoutScan.InputTokens != nil ||
		withoutScan.OutputTokens != nil {
		t.Fatalf("no-scan populated usage: %+v", withoutScan)
	}
	if withoutScan.Bytes != int64(len(responseBody)) {
		t.Fatalf("no-scan bytes = %d, want %d",
			withoutScan.Bytes, len(responseBody))
	}

	var withScan Result
	proxyScan := NewUpstreamProxy(transport, Upstream{
		Scheme:    "http",
		Host:      host,
		ScanUsage: true,
	}, func(result Result) {
		withScan = result
	})
	req = httptest.NewRequest(
		http.MethodPost, "http://example.com/", strings.NewReader(requestBody))
	rec = httptest.NewRecorder()
	proxyScan.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("scan status = %d, want 200", rec.Code)
	}
	if withScan.Model != "claude-test" ||
		withScan.InputTokens == nil || *withScan.InputTokens != 11 ||
		withScan.OutputTokens == nil || *withScan.OutputTokens != 22 ||
		withScan.Bytes != int64(len(responseBody)) {
		t.Fatalf("scan result = %+v", withScan)
	}
}

func TestUpstreamProxyHeaderRewriting(t *testing.T) {
	var (
		mu         sync.Mutex
		seenHeader http.Header
		seenHost   string
	)
	upstreamServer := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenHeader = r.Header.Clone()
			seenHost = r.Host
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
	defer upstreamServer.Close()
	host := strings.TrimPrefix(upstreamServer.URL, "http://")
	transport := NewTransportWithDialer(time.Second, nil, nil)
	defer transport.CloseIdleConnections()

	proxy := NewUpstreamProxy(transport, Upstream{
		Scheme:          "http",
		Host:            host,
		Header:          "Authorization",
		Value:           "Bearer real-secret",
		DropCredentials: true,
	}, nil)
	req := httptest.NewRequest(http.MethodGet, "http://box.local/v1", nil)
	req.Header.Set("Authorization", "Bearer box-fake")
	req.Header.Set("X-Api-Key", "box-key")
	req.Header.Set("Proxy-Authorization", "Basic cHJpc29uOnRva2Vu")
	req.Header.Set("X-Forwarded-For", "10.0.0.2")
	req.Header.Set("Forwarded", "for=10.0.0.2")
	req.Header.Set("X-Real-Ip", "10.0.0.2")
	req.Header.Set("X-Keep", "yes")
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	mu.Lock()
	gotHost := seenHost
	gotHeader := seenHeader
	mu.Unlock()
	if gotHost != host {
		t.Fatalf("Host = %q, want %q", gotHost, host)
	}
	if gotHeader.Get("Authorization") != "Bearer real-secret" {
		t.Fatalf("Authorization = %q", gotHeader.Get("Authorization"))
	}
	for _, stripped := range []string{
		"X-Api-Key", "Proxy-Authorization", "X-Forwarded-For",
		"Forwarded", "X-Real-Ip",
	} {
		if gotHeader.Get(stripped) != "" {
			t.Fatalf("%s was not stripped: %q",
				stripped, gotHeader.Get(stripped))
		}
	}
	if gotHeader.Get("X-Keep") != "yes" {
		t.Fatalf("X-Keep = %q, want yes", gotHeader.Get("X-Keep"))
	}

	passthrough := NewUpstreamProxy(transport, Upstream{
		Scheme:          "http",
		Host:            host,
		DropCredentials: false,
	}, nil)
	req = httptest.NewRequest(http.MethodGet, "http://box.local/v1", nil)
	req.Header.Set("Authorization", "Bearer caller-token")
	req.Header.Set("Proxy-Authorization", "Basic cHJpc29uOnRva2Vu")
	rec = httptest.NewRecorder()
	passthrough.ServeHTTP(rec, req)
	mu.Lock()
	gotHeader = seenHeader
	mu.Unlock()
	if gotHeader.Get("Authorization") != "Bearer caller-token" {
		t.Fatalf("passthrough Authorization = %q",
			gotHeader.Get("Authorization"))
	}
	if gotHeader.Get("Proxy-Authorization") != "" {
		t.Fatalf("passthrough Proxy-Authorization = %q",
			gotHeader.Get("Proxy-Authorization"))
	}
}

func TestUpstreamProxyClientCanceledLogsClientGone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		cancel()
		return nil, context.Canceled
	})
	var got Result
	proxy := NewUpstreamProxy(transport, Upstream{
		Scheme: "http",
		Host:   "example.com:80",
	}, func(result Result) {
		got = result
	})
	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil).
		WithContext(ctx)
	proxy.ServeHTTP(httptest.NewRecorder(), req)
	if !got.ClientGone || got.Status != StatusClientGone {
		t.Fatalf("result = %+v, want ClientGone=true Status=%d",
			got, StatusClientGone)
	}
}

func TestUsageScannerReusesScratchBuffer(t *testing.T) {
	scanner := &UsageScanner{}
	scanner.Feed(nil)
	scanner.Feed([]byte{})
	prefix := strings.Repeat("a", 200)
	scanner.Feed([]byte(`{"prefix":"` + prefix + `","input_tok`))
	scanner.Feed([]byte(`ens":42}`))
	firstCap := cap(scanner.scratch)
	if firstCap == 0 {
		t.Fatal("scratch buffer was not allocated on second chunk")
	}
	for range 20 {
		scanner.Feed([]byte(`{"chunk":"noop"}`))
	}
	if cap(scanner.scratch) != firstCap {
		t.Fatalf("scratch capacity grew from %d to %d",
			firstCap, cap(scanner.scratch))
	}
	if scanner.InputTokens == nil || *scanner.InputTokens != 42 {
		t.Fatalf("InputTokens = %v, want 42", scanner.InputTokens)
	}
}

func TestServeConnectionClosesUnacceptedConnection(t *testing.T) {
	server := &http.Server{Handler: http.NotFoundHandler()}
	server.Close()

	client, serverSide := net.Pipe()
	defer client.Close()
	if err := ServeConnection(server, serverSide); err != nil {
		t.Fatalf("ServeConnection: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("peer Read after ServeConnection = %v, want io.EOF", err)
	}

	tlsClient, tlsServerSide := net.Pipe()
	defer tlsClient.Close()
	tlsConfig := &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return nil, errors.New("unused")
		},
	}
	if err := ServeTLSConnection(server, tlsServerSide, tlsConfig); err != nil {
		t.Fatalf("ServeTLSConnection: %v", err)
	}
	_ = tlsClient.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := tlsClient.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("peer Read after ServeTLSConnection = %v, want io.EOF", err)
	}

	errClient, errServerSide := net.Pipe()
	defer errClient.Close()
	if err := ServeTLSConnection(&http.Server{}, errServerSide, &tls.Config{}); err == nil {
		t.Fatal("ServeTLSConnection(empty TLS config) = nil, want error")
	}
	_ = errClient.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := errClient.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("peer Read after failed ServeTLSConnection = %v, want io.EOF",
			err)
	}
}

type failingReadCloser struct {
	chunks []string
	errs   []error
	index  int
}

func (f *failingReadCloser) Read(buffer []byte) (int, error) {
	if f.index < len(f.chunks) {
		count := copy(buffer, f.chunks[f.index])
		f.index++
		return count, nil
	}
	errIndex := f.index - len(f.chunks)
	f.index++
	if errIndex < len(f.errs) {
		return 0, f.errs[errIndex]
	}
	return 0, io.EOF
}

func (f *failingReadCloser) Close() error {
	return nil
}

func TestScanningBodyRecordsFirstReadError(t *testing.T) {
	firstErr := errors.New("stream reset")
	secondErr := errors.New("later error")
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body: &failingReadCloser{
				chunks: []string{"partial"},
				errs:   []error{firstErr, secondErr},
			},
			Request: r,
		}, nil
	})
	var got Result
	proxy := NewUpstreamProxy(transport, Upstream{
		Scheme: "http",
		Host:   "example.com:80",
	}, func(result Result) {
		got = result
	})
	func() {
		defer func() {
			recovered := recover()
			if recovered != nil && recovered != http.ErrAbortHandler {
				panic(recovered)
			}
		}()
		req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
		proxy.ServeHTTP(httptest.NewRecorder(), req)
	}()
	if got.Status != http.StatusOK || got.Bytes != 7 ||
		got.Error != firstErr.Error() {
		t.Fatalf("result = %+v, want Status=200 Bytes=7 Error=%q",
			got, firstErr.Error())
	}

	var direct Result
	body := &scanningBody{
		ReadCloser: &failingReadCloser{errs: []error{firstErr, secondErr}},
		exchange: &exchange{onDone: func(result Result) {
			direct = result
		}},
		status: http.StatusOK,
	}
	_, _ = body.Read(make([]byte, 8))
	_, _ = body.Read(make([]byte, 8))
	_ = body.Close()
	if direct.Error != firstErr.Error() || direct.ClientGone {
		t.Fatalf("direct = %+v, want Error=%q ClientGone=false",
			direct, firstErr.Error())
	}
}

func TestScanningBodyMarksMidStreamCancelAsClientGone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		cancel()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body: &failingReadCloser{
				chunks: []string{"part"},
				errs:   []error{context.Canceled},
			},
			Request: r,
		}, nil
	})
	var got Result
	proxy := NewUpstreamProxy(transport, Upstream{
		Scheme: "http",
		Host:   "example.com:80",
	}, func(result Result) {
		got = result
	})
	func() {
		defer func() {
			recovered := recover()
			if recovered != nil && recovered != http.ErrAbortHandler {
				panic(recovered)
			}
		}()
		req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil).
			WithContext(ctx)
		proxy.ServeHTTP(httptest.NewRecorder(), req)
	}()
	if !got.ClientGone || got.Status != http.StatusOK ||
		got.Error != context.Canceled.Error() {
		t.Fatalf("result = %+v, want ClientGone=true Status=200 Error=%q",
			got, context.Canceled.Error())
	}
}
