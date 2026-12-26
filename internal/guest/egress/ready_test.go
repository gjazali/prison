package egress

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/guest/boxapi"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestResolvConf(t *testing.T) {
	content := resolvConfContent()
	want := "# written by prison\nnameserver 127.0.0.53\noptions ndots:1\n"
	if content != want {
		t.Fatalf("resolvConfContent() = %q, want %q", content, want)
	}
	if !resolvConfClaimed(content) {
		t.Fatal("resolvConfClaimed(guest content) = false, want true")
	}
	if resolvConfClaimed("nameserver 192.168.64.1\n") {
		t.Fatal("resolvConfClaimed(runtime content) = true, want false")
	}
	path := filepath.Join(t.TempDir(), "resolv.conf")
	_ = os.WriteFile(path, []byte("nameserver 1.1.1.1\n"), 0o644)
	if err := checkReady(path, "127.0.0.1:1", readyTimeout); err == nil {
		t.Fatal("checkReady(unclaimed) = nil, want an error")
	}
}

func TestFirstLiteralHost(t *testing.T) {
	body := "# comment\n\n*.googleapis.com:443\ngithub.com:443\npypi.org\n"
	if got := firstLiteralHost(body); got != "github.com" {
		t.Errorf("firstLiteralHost = %q, want github.com", got)
	}
	if got := firstLiteralHost("*.example.com\n"); got != "" {
		t.Errorf("firstLiteralHost(wildcard only) = %q, want empty", got)
	}
}

func TestCheckBrokerReady(t *testing.T) {
	clientWith := func(status int, body string) *boxapi.Client {
		return boxapi.NewWithHTTPClient("http://broker.prison", &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: status,
					Status:     http.StatusText(status),
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}),
		})
	}
	if err := checkBrokerReady(context.Background(),
		clientWith(http.StatusOK, "*.example.com\n"),
		"127.0.0.1:1", readyTimeout); err != nil {
		t.Fatalf("checkBrokerReady(wildcard ok) = %v, want nil", err)
	}
	if err := checkBrokerReady(context.Background(),
		clientWith(http.StatusOK, "\n"),
		"127.0.0.1:1", readyTimeout); err == nil {
		t.Fatal("checkBrokerReady(empty hosts) = nil, want error")
	}
	if err := checkBrokerReady(context.Background(),
		clientWith(http.StatusProxyAuthRequired, "denied"),
		"127.0.0.1:1", readyTimeout); err == nil {
		t.Fatal("checkBrokerReady(407) = nil, want error")
	}
}
