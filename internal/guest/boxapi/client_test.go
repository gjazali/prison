package boxapi

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"prison/internal/broker/protocol"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestClientRejectsOversizedResponse(t *testing.T) {
	oversized := `{"signature":"` +
		strings.Repeat("a", maxSignResponseBytes) + `"}`
	client := NewWithHTTPClient("http://broker.prison", &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(oversized)),
			}, nil
		}),
	})
	if _, err := client.Sign(context.Background(), "k", []byte("x"),
		"git"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("Sign(oversized) = %v, want size limit error", err)
	}
	if _, err := client.Keys(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("Keys(oversized) = %v, want size limit error", err)
	}
}

func TestClientFetchBodyAndErrors(t *testing.T) {
	client := NewWithHTTPClient("http://broker.prison", &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case protocol.PathHosts:
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Body:       io.NopCloser(strings.NewReader("example.com\n")),
				}, nil
			case "/json-err":
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Status:     "403 Forbidden",
					Body: io.NopCloser(strings.NewReader(
						`{"error":{"message":"vault is locked"}}`)),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusProxyAuthRequired,
					Status:     "407 Proxy Authentication Required",
					Body:       io.NopCloser(strings.NewReader("denied")),
				}, nil
			}
		}),
	})

	body, err := client.FetchBody(context.Background(), protocol.PathHosts,
		MaxAnswerBytes)
	if err != nil || string(body) != "example.com\n" {
		t.Fatalf("FetchBody() = %q, %v, want example.com", body, err)
	}
	if _, err := client.FetchBody(context.Background(), "/json-err",
		MaxAnswerBytes); err == nil || err.Error() != "vault is locked" {
		t.Fatalf("FetchBody(json err) = %v, want vault is locked", err)
	}
	if _, err := client.FetchBody(context.Background(), "/plain-err",
		MaxAnswerBytes); err == nil || !strings.Contains(err.Error(), "407") {
		t.Fatalf("FetchBody(plain err) = %v, want 407 error", err)
	}
}

func TestClientFetchHostsLongPollAndNotModified(t *testing.T) {
	var seenQuery string
	client := NewWithHTTPClient("http://broker.prison", &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			seenQuery = r.URL.RawQuery
			headers := make(http.Header)
			headers.Set(protocol.HeaderHostsVersion, "v2")
			if r.URL.Query().Get("since") == "v2" {
				return &http.Response{
					StatusCode: http.StatusNotModified,
					Status:     "304 Not Modified",
					Header:     headers,
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     headers,
				Body:       io.NopCloser(strings.NewReader("github.com\n")),
			}, nil
		}),
	})

	first, err := client.FetchHosts(context.Background(), "", 0)
	if err != nil || first.NotModified || first.Version != "v2" ||
		string(first.Body) != "github.com\n" {
		t.Fatalf("FetchHosts(initial) = %+v, %v", first, err)
	}
	second, err := client.FetchHosts(context.Background(), "v2", 5*time.Second)
	if err != nil || !second.NotModified || second.Version != "v2" {
		t.Fatalf("FetchHosts(304) = %+v, %v", second, err)
	}
	if !strings.Contains(seenQuery, "since=v2") ||
		!strings.Contains(seenQuery, "wait=5s") {
		t.Fatalf("query = %q, want since=v2 and wait=5s", seenQuery)
	}
}
