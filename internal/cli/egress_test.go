package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"prison/internal/broker"
	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/state"
)

func startTestBroker(t *testing.T, rootPath string) (*control.Client, func()) {
	t.Helper()
	root, err := state.OpenRoot(rootPath)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- broker.Run(ctx, broker.Options{
			Root:    root,
			Version: Version,
		})
	}()
	client := control.NewClient(root.BrokerSocket())
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for !client.Alive(context.Background()) {
		select {
		case err := <-done:
			cancel()
			t.Fatalf("test broker exited before starting: %v", err)
		case <-deadline.C:
			cancel()
			t.Fatal("test broker did not start")
		case <-ticker.C:
		}
	}
	stop := func() {
		_ = client.Shutdown(context.Background())
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("test broker did not stop")
		}
	}
	return client, stop
}

// shortTestDir keeps Unix socket paths under macOS's 104-byte sun_path limit.
func shortTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "prison-cli-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func runCLIForTest(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	command := newRootCommand()
	command.SetOut(&out)
	command.SetErr(&out)
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), err
}

func TestEgressAddUpdatesPrisonTOMLAutoTrustsAndPushesLive(t *testing.T) {
	base := shortTestDir(t)
	rootDir := filepath.Join(base, "root")
	projectDir := filepath.Join(base, "app")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRISON_ROOT", rootDir)
	t.Chdir(projectDir)

	client, stop := startTestBroker(t, rootDir)
	defer stop()

	// Add via full URL + pattern when prison.toml does not exist yet.
	out, err := runCLIForTest(t, "egress", "add",
		"https://docs.rs/tokio/latest", "api.example.com:8443")
	if err != nil {
		t.Fatalf("egress add: %v\n%s", err, out)
	}
	if !strings.Contains(out, "applied live") {
		t.Fatalf("output = %q, want applied live", out)
	}

	// Verify prison.toml was created with normalized hosts and auto-trusted.
	raw, err := os.ReadFile(filepath.Join(projectDir, "prison.toml"))
	if err != nil {
		t.Fatalf("read prison.toml: %v", err)
	}
	parsed, err := config.LoadProject("prison.toml", raw)
	if err != nil {
		t.Fatalf("LoadProject: %v\n%s", err, raw)
	}
	wantHosts := []string{"docs.rs", "api.example.com:8443"}
	if !slices.Equal(parsed.Egress.Hosts, wantHosts) {
		t.Fatalf("prison.toml egress = %v, want %v", parsed.Egress.Hosts, wantHosts)
	}

	env, err := loadEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	opened, err := env.Open(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	if !opened.ConfigTrusted {
		t.Fatal("prison.toml should be trusted after `prison egress add`")
	}

	// Verify the running broker already has the new profile hosts.
	egress, err := client.ProjectEgress(context.Background(), opened.Project.ID)
	if err != nil {
		t.Fatalf("ProjectEgress: %v", err)
	}
	if !slices.Contains(egress.Profile, "docs.rs") ||
		!slices.Contains(egress.Profile, "api.example.com:8443") {
		t.Fatalf("broker profile egress = %v, want %v", egress.Profile, wantHosts)
	}

	// List shows both hosts attributed to prison.toml.
	listOut, err := runCLIForTest(t, "egress", "list")
	if err != nil {
		t.Fatalf("egress list: %v", err)
	}
	if !strings.Contains(listOut, "docs.rs") || !strings.Contains(listOut, "prison.toml") {
		t.Fatalf("egress list output:\n%s", listOut)
	}

	// Remove one host from prison.toml and verify live removal on broker.
	rmOut, err := runCLIForTest(t, "egress", "rm", "docs.rs")
	if err != nil {
		t.Fatalf("egress rm: %v\n%s", err, rmOut)
	}
	raw, _ = os.ReadFile(filepath.Join(projectDir, "prison.toml"))
	parsed, err = config.LoadProject("prison.toml", raw)
	if err != nil {
		t.Fatalf("LoadProject after rm: %v", err)
	}
	if !slices.Equal(parsed.Egress.Hosts, []string{"api.example.com:8443"}) {
		t.Fatalf("prison.toml after rm = %v, want [api.example.com:8443]", parsed.Egress.Hosts)
	}
	egress, err = client.ProjectEgress(context.Background(), opened.Project.ID)
	if err != nil {
		t.Fatalf("ProjectEgress after rm: %v", err)
	}
	if slices.Contains(egress.Profile, "docs.rs") {
		t.Fatalf("docs.rs still in broker profile after rm: %v", egress.Profile)
	}
}

func TestEgressAddRefusesUntrustedPrisonTOML(t *testing.T) {
	base := shortTestDir(t)
	rootDir := filepath.Join(base, "root")
	projectDir := filepath.Join(base, "app")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRISON_ROOT", rootDir)
	t.Chdir(projectDir)

	// Simulate an untrusted prison.toml (e.g. modified by the box).
	untrusted := "[box]\nsudo = true\n"
	if err := os.WriteFile(filepath.Join(projectDir, "prison.toml"), []byte(untrusted), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := runCLIForTest(t, "egress", "add", "docs.rs")
	if err == nil || !strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("egress add with untrusted prison.toml = %v, want untrusted error", err)
	}

	// Verify prison.toml stayed untrusted and unmodified.
	env, err := loadEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	opened, err := env.Open(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	if opened.ConfigTrusted {
		t.Fatal("untrusted prison.toml must NOT become trusted")
	}
	raw, _ := os.ReadFile(filepath.Join(projectDir, "prison.toml"))
	if string(raw) != untrusted {
		t.Fatalf("prison.toml was modified: %q", raw)
	}
}

func TestEgressTempAndLocalScopes(t *testing.T) {
	base := shortTestDir(t)
	rootDir := filepath.Join(base, "root")
	projectDir := filepath.Join(base, "app")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRISON_ROOT", rootDir)
	t.Chdir(projectDir)

	client, stop := startTestBroker(t, rootDir)
	defer stop()

	// --temp adds in-memory on broker without creating prison.toml.
	out, err := runCLIForTest(t, "egress", "add", "--temp", "--ttl", "10m", "ephemeral.example.com")
	if err != nil {
		t.Fatalf("egress add --temp: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(projectDir, "prison.toml")); !os.IsNotExist(err) {
		t.Fatalf("prison.toml should not be created by --temp, stat err = %v", err)
	}

	// --local writes to ~/.prison/projects/<id>/egress-allow and reloads broker.
	out, err = runCLIForTest(t, "egress", "add", "--local", "localonly.example.com")
	if err != nil {
		t.Fatalf("egress add --local: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(projectDir, "prison.toml")); !os.IsNotExist(err) {
		t.Fatalf("prison.toml should not be created by --local, stat err = %v", err)
	}

	env, _ := loadEnvironment()
	opened, _ := env.Open(projectDir)
	egress, err := client.ProjectEgress(context.Background(), opened.Project.ID)
	if err != nil {
		t.Fatalf("ProjectEgress: %v", err)
	}
	if len(egress.Temporary) != 1 || egress.Temporary[0].Pattern != "ephemeral.example.com" {
		t.Fatalf("Temporary = %+v", egress.Temporary)
	}
	if !slices.Contains(egress.Local, "localonly.example.com") {
		t.Fatalf("Local = %v", egress.Local)
	}

	listOut, err := runCLIForTest(t, "egress", "list")
	if err != nil {
		t.Fatalf("egress list: %v", err)
	}
	if !strings.Contains(listOut, "ephemeral.example.com") ||
		!strings.Contains(listOut, "temp (") ||
		!strings.Contains(listOut, "localonly.example.com") {
		t.Fatalf("egress list output:\n%s", listOut)
	}

	// Remove both with default `egress rm`.
	if _, err := runCLIForTest(t, "egress", "rm", "ephemeral.example.com", "localonly.example.com"); err != nil {
		t.Fatalf("egress rm: %v", err)
	}
	egress, err = client.ProjectEgress(context.Background(), opened.Project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(egress.Temporary) != 0 || len(egress.Local) != 0 {
		t.Fatalf("after rm: temp=%+v local=%v", egress.Temporary, egress.Local)
	}
}

func TestTrustPushesUpdatedProfileToRunningBroker(t *testing.T) {
	base := shortTestDir(t)
	rootDir := filepath.Join(base, "root")
	projectDir := filepath.Join(base, "app")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRISON_ROOT", rootDir)
	t.Chdir(projectDir)

	client, stop := startTestBroker(t, rootDir)
	defer stop()

	content := "[egress]\nhosts = [\"trusted-live.example.com\"]\n"
	if err := os.WriteFile(filepath.Join(projectDir, "prison.toml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := runCLIForTest(t, "trust", "--yes"); err != nil {
		t.Fatalf("prison trust --yes: %v", err)
	}

	env, err := loadEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	opened, err := env.Open(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	if !opened.ConfigTrusted {
		t.Fatal("prison.toml should be trusted")
	}
	egress, err := client.ProjectEgress(context.Background(), opened.Project.ID)
	if err != nil {
		t.Fatalf("ProjectEgress: %v", err)
	}
	if !slices.Contains(egress.Profile, "trusted-live.example.com") {
		t.Fatalf("broker profile egress after `prison trust` = %v, want trusted-live.example.com",
			egress.Profile)
	}
}

func TestNormalizeEgressArgumentsProtocolsAndIPs(t *testing.T) {
	got, err := normalizeEgressArguments([]string{
		"time.cloudflare.com:123/udp",
		"quic.example.com:443/any",
		"10.0.0.0/24:53/udp",
		"10.0.0.1/32:53/udp",
		"10.0.0.1:53/udp",
		"https://[2606:4700:4700::1111]:8443/path",
		"https://[2606:4700:4700::1111]/path",
		"[2001:db8::/32]:443/any",
	})
	if err != nil {
		t.Fatalf("normalizeEgressArguments: %v", err)
	}
	want := []string{
		"time.cloudflare.com:123/udp",
		"quic.example.com:443/any",
		"10.0.0.0/24:53/udp",
		"10.0.0.1:53/udp",
		"[2606:4700:4700::1111]:8443",
		"[2606:4700:4700::1111]",
		"[2001:db8::/32]:443/any",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("normalizeEgressArguments = %v, want %v", got, want)
	}
}
