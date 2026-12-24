package relay

import (
	"context"
	"errors"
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
		Scheme: "http",
		Host:   "example.com:80",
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
