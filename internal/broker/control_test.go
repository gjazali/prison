package broker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"prison/internal/broker/ca"
	"prison/internal/broker/control"
	"prison/internal/broker/protocol"
	"prison/internal/state"
	"prison/internal/vault"
)

func TestControlAPI(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()

	status, err := h.client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.Version != "test" || status.StateRoot != h.root.Path || status.PID != os.Getpid() ||
		status.Vault != control.VaultAbsent || len(status.Projects) != 1 ||
		status.Projects[0] != h.project.ID || len(status.Listeners) != 1 || !status.Listeners[0].Bound {
		t.Fatalf("status = %+v", status)
	}
	if pid, ok := h.root.BrokerPID(); !ok || pid != os.Getpid() {
		t.Fatalf("pid file = %d, %v", pid, ok)
	}

	api := h.tunnelClient(protocol.BrokerHost)
	hostsBefore := readLines(t, api, protocol.PathHosts)
	if containsLine(hostsBefore, "example.org") {
		t.Fatal("example.org allowed before the profile named it")
	}
	err = h.client.UpdateProject(ctx, h.project.ID, control.ProjectUpdate{
		Profile: &control.Profile{Egress: []string{"example.org"}, Written: time.Now()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !containsLine(readLines(t, api, protocol.PathHosts), "example.org") {
		t.Fatal("the profile update did not reload the allowlist")
	}
	if saved, err := h.project.Profile(); err != nil || saved == nil || len(saved.Egress) != 1 {
		t.Fatalf("profile.json = %+v, %v", saved, err)
	}
	if err := h.client.UpdateProject(ctx, "nothex", control.ProjectUpdate{}); err == nil {
		t.Fatal("a bad project id was accepted")
	}

	h.createVault(
		routeSecret("api", "api.example.com", vault.RouteSpec{BaseURLVariable: "API_URL", TokenVariable: "API_KEY", TokenPlaceholder: "sk_test_placeholder"}),
		routeSecret("clash", "api.example.com", vault.RouteSpec{BaseURLVariable: "SHARED"}),
		&vault.Secret{Name: "tok", Mode: vault.ModeExpose, Value: "exposed-value",
			Expose: &vault.ExposeSpec{Variable: "SHARED"}},
		&vault.Secret{Name: "hidden", Mode: vault.ModeExpose, Value: "not granted",
			Expose: &vault.ExposeSpec{Variable: "HIDDEN"}},
	)
	h.grant("api", "clash", "tok")
	status, _ = h.client.Status(ctx)
	if status.Vault != control.VaultLocked {
		t.Fatalf("vault = %q, want locked", status.Vault)
	}
	if lines, err := h.client.ProjectEnvironment(ctx, h.project.ID); err != nil || len(lines) != 0 {
		t.Fatalf("environment while locked = %v, %v", lines, err)
	}

	err = h.client.Unlock(ctx, "wrong")
	var controlError *control.Error
	if !errors.As(err, &controlError) || controlError.Status != http.StatusBadRequest ||
		!strings.Contains(controlError.Message, "wrong passphrase") {
		t.Fatalf("Unlock(wrong) = %v", err)
	}
	h.unlock()
	status, _ = h.client.Status(ctx)
	if status.Vault != control.VaultUnlocked {
		t.Fatalf("vault = %q, want unlocked", status.Vault)
	}
	want := []string{
		"API_KEY=sk_test_placeholder",
		"API_URL=http://" + protocol.RouteHost("api"),
		"SHARED=exposed-value",
	}
	lines, err := h.client.ProjectEnvironment(ctx, h.project.ID)
	if err != nil || strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("environment = %v, %v, want %v", lines, err, want)
	}
	if got := readLines(t, api, protocol.PathEnvironment); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("/v1/environment = %v, want %v", got, want)
	}
	if _, err := h.client.ProjectEnvironment(ctx, "0123456789ab"); err == nil {
		t.Fatal("an unknown project had an environment")
	}

	entries, err := h.client.Log(ctx, control.LogQuery{Kind: "sign", Limit: 5})
	if err != nil || entries == nil {
		t.Fatalf("Log = %v, %v", entries, err)
	}

	if err := h.client.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-h.runDone:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
		h.runDone <- nil
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after shutdown")
	}
	if _, err := os.Lstat(h.root.BrokerSocket()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket after shutdown: %v", err)
	}
	if _, ok := h.root.BrokerPID(); ok {
		t.Fatal("pid file survived shutdown")
	}
	if h.client.Alive(ctx) {
		t.Fatal("Alive = true after shutdown, want false")
	}
}

func TestPollerPicksUpChanges(t *testing.T) {
	h := newHarness(t, func(h *harness, options *Options) {
		h.setEgressAllow("first.example")
	})
	if err := os.WriteFile(h.project.EgressAllowFile(), []byte("second.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(3 * time.Second)
	os.Chtimes(h.project.EgressAllowFile(), future, future)
	api := h.tunnelClient(protocol.BrokerHost)
	waitFor(t, 6*time.Second, "the poller to reload egress-allow", func() bool {
		return containsLine(readLines(t, api, protocol.PathHosts), "second.example")
	})
}

func TestEnsureRunning(t *testing.T) {
	directory := shortTempDir(t)
	root, err := state.OpenRoot(filepath.Join(directory, "root"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root.BrokerSocket(), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 4)
	spawns := 0
	spawnVersion := func(version string) func() error {
		return func() error {
			spawns++
			options := Options{Root: root, Version: version}
			go func() { runDone <- Run(ctx, options) }()
			return nil
		}
	}
	if _, err := control.EnsureRunning(ctx, control.EnsureOptions{
		SocketPath:   root.BrokerSocket(),
		LogDirectory: root.Path,
		Version:      "v1",
	}); err == nil {
		t.Fatal("EnsureRunning with nil Spawn = nil, want an error")
	}
	client, err := control.EnsureRunning(ctx, control.EnsureOptions{
		SocketPath:   root.BrokerSocket(),
		LogDirectory: root.Path,
		Version:      "v1",
		Spawn:        spawnVersion("v1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if spawns != 1 {
		t.Fatalf("spawns = %d", spawns)
	}
	if _, err := control.EnsureRunning(ctx, control.EnsureOptions{
		SocketPath:   root.BrokerSocket(),
		LogDirectory: root.Path,
		Version:      "v1",
		Spawn:        spawnVersion("v1"),
	}); err != nil || spawns != 1 {
		t.Fatalf("EnsureRunning(v1) = %v, spawns = %d, want nil, 1",
			err, spawns)
	}
	replacement, err := control.EnsureRunning(ctx, control.EnsureOptions{
		SocketPath:   root.BrokerSocket(),
		LogDirectory: root.Path,
		Version:      "v2",
		Spawn:        spawnVersion("v2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if spawns != 2 {
		t.Fatalf("spawns = %d, want 2", spawns)
	}
	status, err := replacement.Status(ctx)
	if err != nil || status.Version != "v2" {
		t.Fatalf("status = %+v, %v", status, err)
	}
	_ = client
	cancel()
	for i := 0; i < 2; i++ {
		select {
		case <-runDone:
		case <-time.After(10 * time.Second):
			t.Fatal("a broker did not stop")
		}
	}
}

func readLines(t *testing.T, api *http.Client, path string) []string {
	t.Helper()
	response, err := api.Get("http://x" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("%s: status %d", path, response.StatusCode)
	}
	body, _ := io.ReadAll(response.Body)
	text := strings.TrimSuffix(string(body), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func containsLine(lines []string, wanted string) bool {
	for _, line := range lines {
		if line == wanted {
			return true
		}
	}
	return false
}

func TestBrokerRestoresPersistedListeners(t *testing.T) {
	directory := shortTempDir(t)
	root, err := state.OpenRoot(filepath.Join(directory, "root"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	runBroker := func() (*control.Client, chan error) {
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Options{Root: root, Version: "v1"})
		}()
		client := control.NewClient(root.BrokerSocket())
		waitFor(t, 5*time.Second, "broker to start", func() bool {
			return client.Alive(ctx)
		})
		return client, done
	}

	first, firstDone := runBroker()
	listener, err := first.Listen(ctx, "127.0.0.1")
	if err != nil || !listener.Bound {
		t.Fatalf("first Listen = %+v, %v, want bound", listener, err)
	}
	saved, err := root.BrokerListeners()
	if err != nil || len(saved) != 1 || saved[0] != "127.0.0.1" {
		t.Fatalf("BrokerListeners = %v, %v, want [127.0.0.1]", saved, err)
	}
	if err := first.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-firstDone; err != nil {
		t.Fatalf("first broker Run: %v", err)
	}

	second, secondDone := runBroker()
	defer func() {
		_ = second.Shutdown(ctx)
		<-secondDone
	}()
	status, err := second.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Listeners) != 1 || status.Listeners[0].Address != "127.0.0.1" || !status.Listeners[0].Bound {
		t.Fatalf("restored listeners = %+v, want bound 127.0.0.1", status.Listeners)
	}
}

func TestBrokerRebindsStaleListener(t *testing.T) {
	directory := shortTempDir(t)
	root, err := state.OpenRoot(filepath.Join(directory, "root"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := newBroker(ctx, Options{Root: root, Version: "v1"})
	defer b.closeListeners()

	first := b.listen("127.0.0.1")
	if !first.Bound || first.Port == 0 {
		t.Fatalf("first listen = %+v, want bound", first)
	}
	var failOnce atomic.Bool
	failOnce.Store(true)
	b.probeListener = func(address string, port int) error {
		if failOnce.Swap(false) {
			return errors.New("stale socket")
		}
		return nil
	}

	rebound := b.listen("127.0.0.1")
	if !rebound.Bound || rebound.Port == 0 {
		t.Fatalf("rebound listen = %+v, want bound", rebound)
	}
	if rebound.Port == first.Port {
		t.Errorf("rebound port = %d, want a fresh listener port", rebound.Port)
	}
}

func TestReloadRefreshesVaultAndClearsOAuthCache(t *testing.T) {
	h := newHarness(t, nil)
	h.createVault(&vault.Secret{
		Name:   "tok",
		Mode:   vault.ModeExpose,
		Value:  "first-val",
		Expose: &vault.ExposeSpec{Variable: "TOK"},
	})
	h.grant("tok")
	h.unlock()

	external, err := vault.Open(h.root.VaultFile(), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	defer external.Lock()
	if _, err := external.PutSecret(&vault.Secret{
		Name:   "tok",
		Mode:   vault.ModeExpose,
		Value:  "secondval",
		Expose: &vault.ExposeSpec{Variable: "TOK"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := h.client.Reload(context.Background()); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	lines, err := h.client.ProjectEnvironment(context.Background(), h.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || lines[0] != "TOK=secondval" {
		t.Fatalf("environment after Reload = %v, want [TOK=secondval]", lines)
	}
}

func TestBrokerRestoreListenersKeepsAbsentInterface(t *testing.T) {
	cases := []struct {
		name  string
		order []string
	}{
		{"local-first", []string{"127.0.0.1", "203.0.113.99"}},
		{"absent-first", []string{"203.0.113.99", "127.0.0.1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := shortTempDir(t)
			root, err := state.OpenRoot(filepath.Join(directory, "root"))
			if err != nil {
				t.Fatal(err)
			}
			if err := root.SaveBrokerListeners(tc.order); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			b := newBroker(ctx, Options{Root: root, Version: "v1"})
			defer b.closeListeners()
			b.restoreListeners()

			gotSaved, err := root.BrokerListeners()
			if err != nil {
				t.Fatal(err)
			}
			if len(gotSaved) != 2 {
				t.Fatalf("saved listeners = %v, want both kept", gotSaved)
			}
			states := b.listenerStates()
			var boundLocal, keptAbsent bool
			for _, listener := range states {
				if listener.Address == "127.0.0.1" && listener.Bound {
					boundLocal = true
				}
				if listener.Address == "203.0.113.99" &&
					!listener.Bound && listener.Error != "" {
					keptAbsent = true
				}
			}
			if !boundLocal || !keptAbsent {
				t.Fatalf("listenerStates = %+v, want bound 127.0.0.1 and kept 203.0.113.99",
					states)
			}
		})
	}
}

func TestStateProfileFromControl(t *testing.T) {
	if got := stateProfileFromControl(nil); got != nil {
		t.Fatalf("stateProfileFromControl(nil) = %+v, want nil", got)
	}
	written := time.Date(2026, 5, 1, 12, 30, 0, 0, time.UTC)
	input := &control.Profile{
		Egress:  []string{"example.org", "*.example.net:8443"},
		Written: written,
		Inmates: []control.InmateRoute{
			{
				Name:                "codex",
				Upstream:            "https://api.example.com",
				Intercept:           true,
				InterceptHosts:      []string{"api.example.com", "auth.example.com"},
				PlaceholderTokenURL: "https://token.example.com",
				PathPrefix:          "/v1",
				Credentials: []control.CredentialSpec{
					{
						Variable:    "API_KEY",
						Header:      "Authorization",
						Prefix:      "Bearer ",
						TokenURL:    "https://oauth.example.com/token",
						ClientID:    "client-1",
						ExchangeURL: "https://oauth.example.com/exchange",
					},
				},
			},
		},
	}

	got := stateProfileFromControl(input)
	if !got.Written.Equal(written) {
		t.Fatalf("Written = %v, want %v", got.Written, written)
	}
	if len(got.Egress) != 2 || got.Egress[0] != "example.org" ||
		got.Egress[1] != "*.example.net:8443" {
		t.Fatalf("Egress = %v", got.Egress)
	}
	if len(got.Inmates) != 1 {
		t.Fatalf("len(Inmates) = %d, want 1", len(got.Inmates))
	}
	inmate := got.Inmates[0]
	if inmate.Name != "codex" ||
		inmate.Upstream != "https://api.example.com" ||
		!inmate.Intercept ||
		len(inmate.InterceptHosts) != 2 ||
		inmate.InterceptHosts[1] != "auth.example.com" ||
		inmate.PlaceholderTokenURL != "https://token.example.com" ||
		inmate.PathPrefix != "/v1" {
		t.Fatalf("Inmate = %+v", inmate)
	}
	if len(inmate.Credentials) != 1 {
		t.Fatalf("len(Credentials) = %d, want 1", len(inmate.Credentials))
	}
	cred := inmate.Credentials[0]
	if cred.Variable != "API_KEY" ||
		cred.Header != "Authorization" ||
		cred.Prefix != "Bearer " ||
		cred.TokenURL != "https://oauth.example.com/token" ||
		cred.ClientID != "client-1" ||
		cred.ExchangeURL != "https://oauth.example.com/exchange" {
		t.Fatalf("Credential = %+v", cred)
	}

	input.Egress[0] = "mutated.example"
	input.Inmates[0].InterceptHosts[0] = "mutated.host"
	if got.Egress[0] != "example.org" ||
		got.Inmates[0].InterceptHosts[0] != "api.example.com" {
		t.Fatal("stateProfileFromControl aliased input slices")
	}
}

func TestVaultAuthorityStore(t *testing.T) {
	opened, err := vault.Create(filepath.Join(t.TempDir(), "secrets.vault"), "pass")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Lock()
	store := vaultAuthorityStore{vault: opened}

	record, ok, err := store.Authority("api.example.com")
	if err != nil || ok || record != nil {
		t.Fatalf("Authority(missing) = %+v, %v, %v, want nil, false, nil",
			record, ok, err)
	}
	if err := store.SetAuthority("api.example.com", nil); err == nil {
		t.Fatal("SetAuthority(nil) = nil, want an error")
	}

	created := time.Date(2026, 5, 1, 8, 0, 0, 0, time.UTC)
	want := &ca.Authority{
		KeyPEM:         "KEY-PEM",
		CertificatePEM: "CERT-PEM",
		Created:        created,
	}
	if err := store.SetAuthority("api.example.com", want); err != nil {
		t.Fatalf("SetAuthority: %v", err)
	}
	got, ok, err := store.Authority("api.example.com")
	if err != nil || !ok || got == nil {
		t.Fatalf("Authority(stored) = %+v, %v, %v", got, ok, err)
	}
	if got.KeyPEM != want.KeyPEM ||
		got.CertificatePEM != want.CertificatePEM ||
		!got.Created.Equal(want.Created) {
		t.Fatalf("Authority = %+v, want %+v", got, want)
	}
}

func TestStatusIsPassiveAndPollerProbesListeners(t *testing.T) {
	directory := shortTempDir(t)
	root, err := state.OpenRoot(filepath.Join(directory, "root"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := newBroker(ctx, Options{Root: root, Version: "v1"})
	defer b.closeListeners()

	first := b.listen("127.0.0.1")
	if !first.Bound || first.Port == 0 {
		t.Fatalf("first listen = %+v, want bound", first)
	}

	var probes atomic.Int32
	var failOnce atomic.Bool
	failOnce.Store(true)
	b.probeListener = func(address string, port int) error {
		probes.Add(1)
		if failOnce.Swap(false) {
			return errors.New("stale socket")
		}
		return nil
	}

	states := b.listenerStates()
	if probes.Load() != 0 {
		t.Fatalf("listenerStates triggered %d probes, want 0", probes.Load())
	}
	if len(states) != 1 || states[0].Port != first.Port || !states[0].Bound {
		t.Fatalf("states = %+v", states)
	}

	b.pollOnce()
	if probes.Load() != 1 {
		t.Fatalf("pollOnce triggered %d probes, want 1", probes.Load())
	}
	after := b.listenerStates()
	if len(after) != 1 || !after[0].Bound || after[0].Port == first.Port {
		t.Fatalf("after pollOnce = %+v, want rebound port != %d",
			after, first.Port)
	}
}

func TestPrecompiledInterceptsOnProjectLoadAndVaultReload(t *testing.T) {
	directory := shortTempDir(t)
	root, err := state.OpenRoot(filepath.Join(directory, "root"))
	if err != nil {
		t.Fatal(err)
	}
	projectDir := filepath.Join(directory, "proj")
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := project.SetGrants([]string{"gh"}); err != nil {
		t.Fatal(err)
	}
	if err := project.SaveProfile(&state.Profile{
		Inmates: []state.InmateRoute{{
			Name:                "agy",
			Upstream:            "api.inmate.test:8443",
			Intercept:           true,
			InterceptHosts:      []string{"*.sub.test"},
			PlaceholderTokenURL: "https://auth.inmate.test:9443/token",
		}},
	}); err != nil {
		t.Fatal(err)
	}

	created, err := vault.Create(root.VaultFile(), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	ghSecret := routeSecret("gh", "api.github.com", vault.RouteSpec{
		Intercept: true,
	})
	if _, err := created.PutSecret(ghSecret); err != nil {
		t.Fatal(err)
	}
	created.Lock()

	b := newBroker(context.Background(), Options{Root: root, Version: "v1"})
	defer b.vaults.lock()
	if err := b.projects.reloadAll(); err != nil {
		t.Fatal(err)
	}
	snapshot := b.projects.snapshot(project.ID)
	if snapshot == nil {
		t.Fatal("snapshot = nil")
	}
	inmate, authHost, ok := snapshot.interceptInmateFor("foo.sub.test", 443)
	if !ok || inmate != "agy" || authHost != "sub.test" {
		t.Fatalf("interceptInmateFor = (%q, %q, %v)", inmate, authHost, ok)
	}
	inmate, tokenPath, ok := snapshot.placeholderTokenInmateFor(
		"auth.inmate.test", 9443)
	if !ok || inmate != "agy" || tokenPath != "/token" {
		t.Fatalf("placeholderTokenInmateFor = (%q, %q, %v)",
			inmate, tokenPath, ok)
	}
	if len(snapshot.inmatePatterns) != 3 {
		t.Fatalf("inmatePatterns = %v, want 3 patterns",
			snapshot.inmatePatterns)
	}

	if _, ok := b.vaults.interceptRouteFor(
		snapshot, "api.github.com", 443); ok {
		t.Fatal("route intercept matched while vault locked")
	}
	if err := b.vaults.unlock(testPassphrase); err != nil {
		t.Fatal(err)
	}
	name, ok := b.vaults.interceptRouteFor(snapshot, "api.github.com", 443)
	if !ok || name != "gh" {
		t.Fatalf("interceptRouteFor after unlock = (%q, %v), want gh",
			name, ok)
	}

	ext, err := vault.Open(root.VaultFile(), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	updatedSecret := routeSecret("gh", "enterprise.github.test:8443",
		vault.RouteSpec{Intercept: true})
	if _, err := ext.PutSecret(updatedSecret); err != nil {
		t.Fatal(err)
	}
	ext.Lock()
	if err := b.vaults.reload(); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.vaults.interceptRouteFor(
		snapshot, "api.github.com", 443); ok {
		t.Fatal("old route intercept survived reload")
	}
	name, ok = b.vaults.interceptRouteFor(
		snapshot, "enterprise.github.test", 8443)
	if !ok || name != "gh" {
		t.Fatalf("interceptRouteFor after reload = (%q, %v), want gh",
			name, ok)
	}

	b.vaults.lock()
	if _, ok := b.vaults.interceptRouteFor(
		snapshot, "enterprise.github.test", 8443); ok {
		t.Fatal("route intercept survived lock")
	}
}
