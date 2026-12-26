package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"prison/internal/broker/brokerlog"
)

func startTestControlServer(
	t *testing.T, handler http.Handler,
) *Client {
	t.Helper()
	// Short temp directories keep socket paths under the macOS `sun_path`
	// limit.
	directory, err := os.MkdirTemp("", "pc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	socketPath := filepath.Join(directory, "broker.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go server.Serve(listener)
	t.Cleanup(func() {
		server.Close()
		listener.Close()
	})
	return NewClient(socketPath)
}

func TestClientRequestsAndResponses(t *testing.T) {
	ctx := context.Background()
	type recordedRequest struct {
		method string
		path   string
		query  string
		body   string
	}
	var (
		mu   sync.Mutex
		last recordedRequest
	)
	mux := http.NewServeMux()
	record := func(r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		last = recordedRequest{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			body:   string(body),
		}
		mu.Unlock()
	}
	lastRequest := func() recordedRequest {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
	handle := func(pattern string, fn http.HandlerFunc) {
		mux.HandleFunc(pattern, fn)
	}
	handle("GET /status", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		_ = json.NewEncoder(w).Encode(Status{
			Version:   "v1.2.3",
			StateRoot: "/tmp/state",
			PID:       42,
			Vault:     VaultUnlocked,
			Projects:  []string{"proj-1"},
			Listeners: []Listener{
				{Address: "127.0.0.1", Port: 8787, Bound: true},
			},
		})
	})
	handle("POST /listen", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		var req ListenRequest
		_ = json.Unmarshal([]byte(lastRequest().body), &req)
		_ = json.NewEncoder(w).Encode(Listener{
			Address: req.Address,
			Port:    8787,
			Bound:   true,
		})
	})
	handle("PUT /projects/{id}", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.WriteHeader(http.StatusNoContent)
	})
	handle("GET /projects/{id}/egress",
		func(w http.ResponseWriter, r *http.Request) {
			record(r)
			_ = json.NewEncoder(w).Encode(ProjectEgress{
				Floor: []string{"api.github.com"},
			})
		})
	handle("POST /projects/{id}/egress",
		func(w http.ResponseWriter, r *http.Request) {
			record(r)
			_ = json.NewEncoder(w).Encode(ProjectEgress{
				Temporary: []TempEgressEntry{{Pattern: "example.org"}},
			})
		})
	handle("GET /projects/{id}/environment",
		func(w http.ResponseWriter, r *http.Request) {
			record(r)
			env := Environment{Variables: []string{"FOO=bar"}}
			_ = json.NewEncoder(w).Encode(env)
		})
	handle("POST /vault/unlock", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.WriteHeader(http.StatusNoContent)
	})
	handle("POST /reload", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.WriteHeader(http.StatusNoContent)
	})
	handle("GET /log", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		_ = json.NewEncoder(w).Encode([]brokerlog.Entry{{
			Kind:    brokerlog.KindEgress,
			Project: "proj-1",
			Host:    "example.org",
		}})
	})
	handle("PUT /publish/{box}", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.WriteHeader(http.StatusNoContent)
	})
	handle("DELETE /publish/{box}",
		func(w http.ResponseWriter, r *http.Request) {
			record(r)
			w.WriteHeader(http.StatusNoContent)
		})
	handle("POST /shutdown", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.WriteHeader(http.StatusNoContent)
	})

	client := startTestControlServer(t, mux)
	if !strings.HasSuffix(client.SocketPath(), "broker.sock") {
		t.Fatalf("SocketPath = %q", client.SocketPath())
	}
	if !client.Alive(ctx) {
		t.Fatal("Alive = false, want true")
	}

	status, err := client.Status(ctx)
	if err != nil || status.Version != "v1.2.3" || status.PID != 42 {
		t.Fatalf("Status = %+v, %v", status, err)
	}

	listener, err := client.Listen(ctx, "127.0.0.1")
	if err != nil || !listener.Bound || listener.Address != "127.0.0.1" {
		t.Fatalf("Listen = %+v, %v", listener, err)
	}
	if got := lastRequest(); got.method != http.MethodPost ||
		got.path != "/listen" {
		t.Fatalf("Listen sent %s %s", got.method, got.path)
	}

	err = client.UpdateProject(ctx, "proj-1", ProjectUpdate{
		Profile: &Profile{Egress: []string{"example.org"}, Written: time.Now()},
	})
	if got := lastRequest(); err != nil || got.method != http.MethodPut ||
		got.path != "/projects/proj-1" {
		t.Fatalf("UpdateProject: err=%v method=%s path=%s",
			err, got.method, got.path)
	}

	egress, err := client.ProjectEgress(ctx, "proj-1")
	if err != nil || len(egress.Floor) != 1 ||
		egress.Floor[0] != "api.github.com" {
		t.Fatalf("ProjectEgress = %+v, %v", egress, err)
	}

	updatedEgress, err := client.UpdateProjectEgress(
		ctx, "proj-1", TempEgressUpdate{
			Add: []string{"example.org"},
			TTL: "10m",
		})
	if err != nil || len(updatedEgress.Temporary) != 1 ||
		updatedEgress.Temporary[0].Pattern != "example.org" {
		t.Fatalf("UpdateProjectEgress = %+v, %v", updatedEgress, err)
	}

	env, err := client.ProjectEnvironment(ctx, "proj-1")
	if err != nil || len(env) != 1 || env[0] != "FOO=bar" {
		t.Fatalf("ProjectEnvironment = %v, %v", env, err)
	}

	if err := client.Unlock(ctx, "secret-pass"); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if got := lastRequest(); !strings.Contains(got.body, `"secret-pass"`) {
		t.Fatalf("Unlock body = %q", got.body)
	}

	if err := client.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	entries, err := client.Log(ctx, LogQuery{
		Kind:    "egress",
		Project: "proj-1",
		Secret:  "gh",
		Inmate:  "claude",
		Limit:   25,
	})
	if err != nil || len(entries) != 1 {
		t.Fatalf("Log = %+v, %v", entries, err)
	}
	gotQuery := lastRequest().query
	for _, part := range []string{
		"kind=egress", "project=proj-1", "secret=gh",
		"inmate=claude", "limit=25",
	} {
		if !strings.Contains(gotQuery, part) {
			t.Fatalf("Log query = %q, missing %q", gotQuery, part)
		}
	}

	if err := client.Publish(ctx, "box-1", PublishRequest{
		Address: "10.0.0.2",
		Ports:   []PortForward{{Host: 8080, Guest: 80}},
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if got := lastRequest(); got.method != http.MethodPut ||
		got.path != "/publish/box-1" {
		t.Fatalf("Publish sent %s %s", got.method, got.path)
	}

	if err := client.Unpublish(ctx, "box-1"); err != nil {
		t.Fatalf("Unpublish: %v", err)
	}
	if got := lastRequest(); got.method != http.MethodDelete ||
		got.path != "/publish/box-1" {
		t.Fatalf("Unpublish sent %s %s", got.method, got.path)
	}

	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := lastRequest(); got.method != http.MethodPost ||
		got.path != "/shutdown" {
		t.Fatalf("Shutdown sent %s %s", got.method, got.path)
	}
}

func TestClientErrorHandling(t *testing.T) {
	ctx := context.Background()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /vault/unlock",
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"wrong passphrase"}}`))
		})
	mux.HandleFunc("POST /reload",
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`plain text failure`))
		})
	mux.HandleFunc("GET /status",
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{broken json`))
		})

	client := startTestControlServer(t, mux)

	err := client.Unlock(ctx, "bad")
	var ctrlErr *Error
	if !errors.As(err, &ctrlErr) || ctrlErr.Status != http.StatusBadRequest ||
		ctrlErr.Message != "wrong passphrase" {
		t.Fatalf("Unlock error = %v, want 400 wrong passphrase", err)
	}

	err = client.Reload(ctx)
	ctrlErr = nil
	if !errors.As(err, &ctrlErr) ||
		ctrlErr.Status != http.StatusInternalServerError ||
		ctrlErr.Message != "" ||
		ctrlErr.Error() != "the broker returned status 500" {
		t.Fatalf("Reload error = %v, want 500 without message", err)
	}

	if _, err := client.Status(ctx); err == nil ||
		!strings.Contains(err.Error(), "not valid JSON") {
		t.Fatalf("Status(invalid JSON) = %v, want invalid JSON error", err)
	}

	missing := NewClient(filepath.Join(t.TempDir(), "missing.sock"))
	if missing.Alive(ctx) {
		t.Fatal("Alive(missing) = true, want false")
	}
	if _, err := missing.Status(ctx); err == nil ||
		!strings.Contains(err.Error(), "cannot reach the broker") {
		t.Fatalf("Status(missing) = %v, want unreachable error", err)
	}
}

func TestEnsureRunningSingleStatusCallOnMatch(t *testing.T) {
	var statusCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		statusCalls.Add(1)
		_ = json.NewEncoder(w).Encode(Status{Version: "v1"})
	})
	client := startTestControlServer(t, mux)

	spawned := false
	got, err := EnsureRunning(context.Background(), EnsureOptions{
		SocketPath: client.SocketPath(),
		Version:    "v1",
		Spawn: func() error {
			spawned = true
			return nil
		},
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if got == nil || spawned {
		t.Fatalf("got=%v spawned=%v, want client without spawn", got, spawned)
	}
	if statusCalls.Load() != 1 {
		t.Fatalf("statusCalls = %d, want 1", statusCalls.Load())
	}
}

func TestEnsureRunningTransientStatusErrorDoesNotShutdown(t *testing.T) {
	directory, err := os.MkdirTemp("", "pc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	socketPath := filepath.Join(directory, "broker.sock")

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	var shutdownCalls atomic.Int32
	brokenMux := http.NewServeMux()
	brokenMux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	brokenMux.HandleFunc("POST /shutdown", func(w http.ResponseWriter, r *http.Request) {
		shutdownCalls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	brokenServer := &http.Server{Handler: brokenMux}
	go brokenServer.Serve(listener)
	t.Cleanup(func() {
		brokenServer.Close()
		listener.Close()
	})

	var replacement *http.Server
	var replacementListener net.Listener
	t.Cleanup(func() {
		if replacement != nil {
			replacement.Close()
		}
		if replacementListener != nil {
			replacementListener.Close()
		}
	})

	spawns := 0
	client, err := EnsureRunning(context.Background(), EnsureOptions{
		SocketPath: socketPath,
		Version:    "v1",
		Spawn: func() error {
			spawns++
			brokenServer.Close()
			listener.Close()
			var listenErr error
			replacementListener, listenErr = net.Listen("unix", socketPath)
			if listenErr != nil {
				return listenErr
			}
			goodMux := http.NewServeMux()
			goodMux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(Status{Version: "v1"})
			})
			replacement = &http.Server{Handler: goodMux}
			go replacement.Serve(replacementListener)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if client == nil || spawns != 1 {
		t.Fatalf("client=%v spawns=%d, want non-nil and 1", client, spawns)
	}
	if shutdownCalls.Load() != 0 {
		t.Fatalf("shutdownCalls = %d, want 0", shutdownCalls.Load())
	}
}

func TestEnsureRunningCanceledContextDoesNotSpawn(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "broker.sock")
	if err := os.WriteFile(socketPath, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	spawned := false
	_, err := EnsureRunning(ctx, EnsureOptions{
		SocketPath: socketPath,
		Version:    "v1",
		Spawn: func() error {
			spawned = true
			return nil
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureRunning(canceled) = %v, want context.Canceled", err)
	}
	if spawned {
		t.Fatal("Spawn was called on a canceled context")
	}
	if _, statErr := os.Stat(socketPath); statErr != nil {
		t.Fatalf("socket file was removed on a canceled context: %v", statErr)
	}
}

func TestEnsureRunningCanceledAfterShutdownDoesNotSpawn(t *testing.T) {
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	conditionCalled := false
	if waitUntil(canceledCtx, time.Second, func() bool {
		conditionCalled = true
		return true
	}) {
		t.Fatal("waitUntil(canceled) = true, want false")
	}
	if conditionCalled {
		t.Fatal("waitUntil called condition on a canceled context")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var statusCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		if statusCalls.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(Status{Version: "v0"})
			return
		}
		cancel()
		<-r.Context().Done()
	})
	mux.HandleFunc("POST /shutdown", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	client := startTestControlServer(t, mux)

	spawned := false
	_, err := EnsureRunning(ctx, EnsureOptions{
		SocketPath: client.SocketPath(),
		Version:    "v1",
		Spawn: func() error {
			spawned = true
			return nil
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureRunning = %v, want context.Canceled", err)
	}
	if statusCalls.Load() < 2 {
		t.Fatalf("statusCalls = %d, want >= 2", statusCalls.Load())
	}
	if spawned {
		t.Fatal("Spawn was called after context cancellation")
	}
	if _, statErr := os.Stat(client.SocketPath()); statErr != nil {
		t.Fatalf("socket file was removed after context cancellation: %v",
			statErr)
	}
}
