package egress

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"prison/internal/broker/protocol"
	"prison/internal/guest/boxapi"
	"prison/internal/policy"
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
		client:           boxapi.NewWithHTTPClient(server.URL, server.Client()),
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
	if !allowList.current().HostMatches("github.com") {
		t.Fatal("github.com must be allowed after initial fetch")
	}
	if allowList.current().HostMatches("added.example.com") {
		t.Fatal("added.example.com must not be allowed yet")
	}

	started := time.Now()
	mu.Lock()
	hostsBody = "github.com\nadded.example.com\n"
	version = "v2"
	old := changed
	changed = make(chan struct{})
	mu.Unlock()
	close(old)

	deadline := time.Now().Add(2 * time.Second)
	for !allowList.current().HostMatches("added.example.com") {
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
		client:        boxapi.NewWithHTTPClient(server.URL, server.Client()),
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
	for !allowList.current().HostMatches("fallback.example.com") {
		if time.Now().After(deadline) {
			t.Fatal("fallback polling did not pick up fallback.example.com")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBrokerRefresherEmptyListBeforeAndAfterInitialLoad(t *testing.T) {
	type reply struct {
		version string
		body    string
	}
	replies := []reply{
		{version: "v0", body: ""},
		{version: "v1", body: "github.com:443\n10.0.0.1:443\n"},
		{version: "v2", body: ""},
	}
	index := 0
	client := boxapi.NewWithHTTPClient("http://broker.prison", &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			current := replies[index]
			index++
			headers := make(http.Header)
			if current.version != "" {
				headers.Set(protocol.HeaderHostsVersion, current.version)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     http.StatusText(http.StatusOK),
				Header:     headers,
				Body:       io.NopCloser(strings.NewReader(current.body)),
			}, nil
		}),
	})

	var callbackPatterns [][]string
	allowList := newAllowListHolder()
	refresher := &brokerRefresher{
		client:    client,
		allowList: allowList,
		onAllowListChange: func(list *policy.AllowList) {
			callbackPatterns = append(callbackPatterns, list.Strings())
		},
		logger: log.New(io.Discard, "", 0),
	}

	res := refresher.refreshHosts(context.Background(), 0)
	if !res.answered || res.changed {
		t.Fatalf("initial empty result = %+v, want answered=true changed=false", res)
	}
	if refresher.haveHosts || refresher.hostsVersion != "" {
		t.Fatalf("after initial empty: haveHosts=%v hostsVersion=%q, want false/empty",
			refresher.haveHosts, refresher.hostsVersion)
	}
	if len(callbackPatterns) != 0 {
		t.Fatalf("callback called on initial empty list: %v", callbackPatterns)
	}

	res = refresher.refreshHosts(context.Background(), 0)
	if !res.answered || !res.changed || !refresher.haveHosts ||
		refresher.hostsVersion != "v1" {
		t.Fatalf("first non-empty result = %+v, version=%q", res,
			refresher.hostsVersion)
	}
	if !allowList.current().HostMatches("github.com") {
		t.Fatal("github.com not allowed after load")
	}

	res = refresher.refreshHosts(context.Background(), 0)
	if !res.answered || !res.changed || refresher.hostsVersion != "v2" {
		t.Fatalf("clearing result = %+v, version=%q", res,
			refresher.hostsVersion)
	}
	if len(allowList.current().Patterns()) != 0 {
		t.Fatalf("allowList not cleared on empty refresh: %v",
			allowList.current().Strings())
	}
	if len(callbackPatterns) != 2 || len(callbackPatterns[1]) != 0 {
		t.Fatalf("callback patterns = %v, want second call with empty list",
			callbackPatterns)
	}
}

func TestBrokerRefresherUnversionedSameCountReplacementNotifiesCallback(t *testing.T) {
	bodies := []string{
		"10.0.0.1:443\n",
		"10.0.0.2:443\n",
	}
	index := 0
	client := boxapi.NewWithHTTPClient("http://broker.prison", &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			body := bodies[index]
			index++
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     http.StatusText(http.StatusOK),
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}),
	})

	var notified [][]string
	allowList := newAllowListHolder()
	refresher := &brokerRefresher{
		client:    client,
		allowList: allowList,
		onAllowListChange: func(list *policy.AllowList) {
			notified = append(notified, list.Strings())
		},
		logger: log.New(io.Discard, "", 0),
	}

	refresher.refreshHosts(context.Background(), 0)
	refresher.refreshHosts(context.Background(), 0)

	if len(notified) != 2 {
		t.Fatalf("onAllowListChange calls = %d, want 2 (%v)",
			len(notified), notified)
	}
	if !slices.Equal(notified[0], []string{"10.0.0.1:443"}) ||
		!slices.Equal(notified[1], []string{"10.0.0.2:443"}) {
		t.Fatalf("notified = %v, want 10.0.0.1:443 then 10.0.0.2:443", notified)
	}
}
