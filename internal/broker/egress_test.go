package broker

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"prison/internal/broker/control"
	"prison/internal/broker/protocol"
	"prison/internal/state"
)

func TestTempEgressControlAndLongPoll(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	api := h.tunnelClient(protocol.BrokerHost)

	// Initial fetch returns a version header.
	resp, err := api.Get("http://x" + protocol.PathHosts)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial /v1/hosts status = %d", resp.StatusCode)
	}
	version1 := resp.Header.Get(protocol.HeaderHostsVersion)
	if version1 == "" {
		t.Fatal("missing X-Prison-Hosts-Version header")
	}
	if strings.Contains(string(body), "live.example.com") {
		t.Fatalf("unexpected live.example.com in initial hosts:\n%s", body)
	}

	// Long-poll with unchanged version times out with 304 Not Modified.
	resp, err = api.Get("http://x" + protocol.PathHosts + "?since=" + version1 + "&wait=80ms")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("unchanged long-poll status = %d, want 304", resp.StatusCode)
	}

	// Start a long-poll and trigger a temporary egress add while it waits.
	type pollOutcome struct {
		status  int
		version string
		body    string
		elapsed time.Duration
		err     error
	}
	waitCh := make(chan pollOutcome, 1)
	go func() {
		started := time.Now()
		r, err := api.Get("http://x" + protocol.PathHosts + "?since=" + version1 + "&wait=5s")
		if err != nil {
			waitCh <- pollOutcome{err: err}
			return
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		waitCh <- pollOutcome{
			status:  r.StatusCode,
			version: r.Header.Get(protocol.HeaderHostsVersion),
			body:    string(b),
			elapsed: time.Since(started),
		}
	}()

	time.Sleep(40 * time.Millisecond)
	summary, err := h.client.UpdateProjectEgress(ctx, h.project.ID, control.TempEgressUpdate{
		Add: []string{"live.example.com", "temp-ttl.example.com:8443"},
	})
	if err != nil {
		t.Fatalf("UpdateProjectEgress: %v", err)
	}
	if len(summary.Temporary) != 2 {
		t.Fatalf("Temporary = %+v, want 2 entries", summary.Temporary)
	}

	outcome := <-waitCh
	if outcome.err != nil {
		t.Fatalf("long-poll error: %v", outcome.err)
	}
	if outcome.status != http.StatusOK {
		t.Fatalf("long-poll status = %d, want 200", outcome.status)
	}
	if outcome.elapsed > 2*time.Second {
		t.Fatalf("long-poll took %s, expected immediate wakeup", outcome.elapsed)
	}
	if outcome.version == "" || outcome.version == version1 {
		t.Fatalf("version = %q, want != %q", outcome.version, version1)
	}
	if !strings.Contains(outcome.body, "live.example.com\n") ||
		!strings.Contains(outcome.body, "temp-ttl.example.com:8443\n") {
		t.Fatalf("updated /v1/hosts missing temp entries:\n%s", outcome.body)
	}

	// Removing a temporary rule wakes a long-poll too.
	version2 := outcome.version
	go func() {
		started := time.Now()
		r, err := api.Get("http://x" + protocol.PathHosts + "?since=" + version2 + "&wait=5s")
		if err != nil {
			waitCh <- pollOutcome{err: err}
			return
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		waitCh <- pollOutcome{
			status:  r.StatusCode,
			version: r.Header.Get(protocol.HeaderHostsVersion),
			body:    string(b),
			elapsed: time.Since(started),
		}
	}()

	time.Sleep(40 * time.Millisecond)
	summary, err = h.client.UpdateProjectEgress(ctx, h.project.ID, control.TempEgressUpdate{
		Remove: []string{"live.example.com"},
	})
	if err != nil {
		t.Fatalf("UpdateProjectEgress remove: %v", err)
	}
	if len(summary.Temporary) != 1 || summary.Temporary[0].Pattern != "temp-ttl.example.com:8443" {
		t.Fatalf("Temporary after remove = %+v", summary.Temporary)
	}
	outcome = <-waitCh
	if outcome.err != nil || outcome.status != http.StatusOK || outcome.elapsed > 2*time.Second {
		t.Fatalf("remove long-poll = %+v", outcome)
	}
	if strings.Contains(outcome.body, "live.example.com\n") {
		t.Fatalf("live.example.com still present after remove:\n%s", outcome.body)
	}

	// Updating profile.json via UpdateProject also wakes a long-poll immediately.
	version3 := outcome.version
	go func() {
		started := time.Now()
		r, err := api.Get("http://x" + protocol.PathHosts + "?since=" + version3 + "&wait=5s")
		if err != nil {
			waitCh <- pollOutcome{err: err}
			return
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		waitCh <- pollOutcome{
			status:  r.StatusCode,
			version: r.Header.Get(protocol.HeaderHostsVersion),
			body:    string(b),
			elapsed: time.Since(started),
		}
	}()

	time.Sleep(40 * time.Millisecond)
	if err := h.client.UpdateProject(ctx, h.project.ID, control.ProjectUpdate{
		Profile: &state.Profile{Egress: []string{"saved.example.org"}, Written: time.Now()},
	}); err != nil {
		t.Fatalf("UpdateProject: %v", err)
	}
	outcome = <-waitCh
	if outcome.err != nil || outcome.status != http.StatusOK || outcome.elapsed > 2*time.Second {
		t.Fatalf("profile long-poll = %+v", outcome)
	}
	if !strings.Contains(outcome.body, "saved.example.org\n") {
		t.Fatalf("saved.example.org missing after UpdateProject:\n%s", outcome.body)
	}

	// Clear removes remaining temporary rules.
	summary, err = h.client.UpdateProjectEgress(ctx, h.project.ID, control.TempEgressUpdate{Clear: true})
	if err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if len(summary.Temporary) != 0 {
		t.Fatalf("Temporary after Clear = %+v, want empty", summary.Temporary)
	}
}

func TestTempEgressTTLExpiresAndNotifies(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	api := h.tunnelClient(protocol.BrokerHost)

	summary, err := h.client.UpdateProjectEgress(ctx, h.project.ID, control.TempEgressUpdate{
		Add: []string{"shortlived.example.com"},
		TTL: "120ms",
	})
	if err != nil {
		t.Fatalf("UpdateProjectEgress with TTL: %v", err)
	}
	if len(summary.Temporary) != 1 || summary.Temporary[0].ExpiresAt == nil {
		t.Fatalf("Temporary = %+v, want 1 entry with ExpiresAt", summary.Temporary)
	}

	resp, err := api.Get("http://x" + protocol.PathHosts)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	version := resp.Header.Get(protocol.HeaderHostsVersion)
	if !strings.Contains(string(body), "shortlived.example.com\n") {
		t.Fatalf("shortlived.example.com missing immediately after add:\n%s", body)
	}

	// Long-poll should wake up as soon as the 120ms TTL expires.
	resp, err = api.Get("http://x" + protocol.PathHosts + "?since=" + version + "&wait=3s")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post-expiry status = %d, want 200", resp.StatusCode)
	}
	if strings.Contains(string(body), "shortlived.example.com\n") {
		t.Fatalf("shortlived.example.com still present after TTL expiry:\n%s", body)
	}

	fetched, err := h.client.ProjectEgress(ctx, h.project.ID)
	if err != nil {
		t.Fatalf("ProjectEgress: %v", err)
	}
	if len(fetched.Temporary) != 0 {
		t.Fatalf("Temporary after expiry = %+v, want empty", fetched.Temporary)
	}
}
