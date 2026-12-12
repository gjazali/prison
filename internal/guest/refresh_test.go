package guest

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"prison/internal/broker/protocol"
)

func TestBrokerRefresherLongPollUpdatesImmediately(t *testing.T) {
	var mu sync.Mutex
	hostsBody := "github.com\n"
	version := "v1"
	changed := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case protocol.PathHosts:
			since := r.URL.Query().Get("since")
			waitText := r.URL.Query().Get("wait")
			wait, _ := time.ParseDuration(waitText)
			if since != "" && wait > 0 {
				timer := time.NewTimer(wait)
				defer timer.Stop()
				for {
					mu.Lock()
					curVersion := version
					curBody := hostsBody
					ch := changed
					mu.Unlock()
					if curVersion != since {
						w.Header().Set(protocol.HeaderHostsVersion, curVersion)
						_, _ = io.WriteString(w, curBody)
						return
					}
					select {
					case <-ch:
					case <-timer.C:
						w.Header().Set(protocol.HeaderHostsVersion, curVersion)
						w.WriteHeader(http.StatusNotModified)
						return
					case <-r.Context().Done():
						return
					}
				}
			}
			mu.Lock()
			curVersion := version
			curBody := hostsBody
			mu.Unlock()
			w.Header().Set(protocol.HeaderHostsVersion, curVersion)
			_, _ = io.WriteString(w, curBody)
		case protocol.PathCertificates:
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	allowList := newAllowListHolder()
	refresher := &brokerRefresher{
		client:           server.Client(),
		baseURL:          server.URL,
		allowList:        allowList,
		logger:           log.New(io.Discard, "", 0),
		pollWaitDuration: 5 * time.Second,
		refreshPeriod:    5 * time.Second,
		retryPeriod:      20 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstAnswer := make(chan struct{})
	go refresher.run(ctx, firstAnswer)

	select {
	case <-firstAnswer:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial host refresh")
	}
	if !allowList.Current().HostMatches("github.com") {
		t.Fatal("github.com should be allowed after initial fetch")
	}
	if allowList.Current().HostMatches("added.example.com") {
		t.Fatal("added.example.com should not be allowed yet")
	}

	// Update broker hosts and verify the guest sees it well under 1s (longPollWait is 5s).
	started := time.Now()
	mu.Lock()
	hostsBody = "github.com\nadded.example.com\n"
	version = "v2"
	old := changed
	changed = make(chan struct{})
	mu.Unlock()
	close(old)

	deadline := time.Now().Add(2 * time.Second)
	for !allowList.Current().HostMatches("added.example.com") {
		if time.Now().After(deadline) {
			t.Fatal("guest did not pick up added.example.com via long-poll")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("update took %s, want immediate wakeup", elapsed)
	}
}

func TestBrokerRefresherFallbackWithoutVersionHeader(t *testing.T) {
	var mu sync.Mutex
	hostsBody := "github.com\n"
	calls := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != protocol.PathHosts {
			w.WriteHeader(http.StatusOK)
			return
		}
		mu.Lock()
		calls++
		if calls >= 2 {
			hostsBody = "github.com\nfallback.example.com\n"
		}
		body := hostsBody
		mu.Unlock()
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()

	allowList := newAllowListHolder()
	refresher := &brokerRefresher{
		client:        server.Client(),
		baseURL:       server.URL,
		allowList:     allowList,
		logger:        log.New(io.Discard, "", 0),
		refreshPeriod: 30 * time.Millisecond,
		retryPeriod:   20 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstAnswer := make(chan struct{})
	go refresher.run(ctx, firstAnswer)
	<-firstAnswer

	deadline := time.Now().Add(2 * time.Second)
	for !allowList.Current().HostMatches("fallback.example.com") {
		if time.Now().After(deadline) {
			t.Fatal("fallback polling did not pick up fallback.example.com")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
