package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/broker/control"
	"prison/internal/plugin"
	"prison/internal/session"
	"prison/internal/state"
	"prison/internal/ui"
	"prison/internal/vault"
)

func TestResolveInmateCredentialVariable(t *testing.T) {
	t.Parallel()
	console := ui.NewConsole(strings.NewReader(""), nil, nil)
	single := &plugin.Inmate{
		Name: "opencode",
		Manifest: plugin.Manifest{
			Auth: &plugin.AuthTable{
				Credentials: []plugin.Credential{{Variable: "OPENCODE_API_KEY"}},
			},
		},
	}
	multi := &plugin.Inmate{
		Name: "claude-code",
		Manifest: plugin.Manifest{
			Auth: &plugin.AuthTable{
				Credentials: []plugin.Credential{
					{Variable: "ANTHROPIC_API_KEY"},
					{Variable: "CLAUDE_CODE_OAUTH_TOKEN"},
				},
			},
		},
	}

	if got, err := resolveInmateCredentialVariable(
		console, single, "", ""); err != nil || got != "OPENCODE_API_KEY" {
		t.Fatalf("single auto = %q, %v", got, err)
	}
	if got, err := resolveInmateCredentialVariable(
		console, multi, "CLAUDE_CODE_OAUTH_TOKEN", ""); err != nil ||
		got != "CLAUDE_CODE_OAUTH_TOKEN" {
		t.Fatalf("multi explicit = %q, %v", got, err)
	}
	if got, err := resolveInmateCredentialVariable(
		console, multi, "", "CLAUDE_CODE_OAUTH_TOKEN"); err != nil ||
		got != "CLAUDE_CODE_OAUTH_TOKEN" {
		t.Fatalf("multi from-env match = %q, %v", got, err)
	}
	if _, err := resolveInmateCredentialVariable(
		console, multi, "BOGUS", ""); err == nil {
		t.Fatal("invalid variable accepted")
	}
}

func TestDescribeBrokerInmateCredentials(t *testing.T) {
	t.Parallel()
	got := describeBrokerInmateCredentials([]control.InmateCredential{
		{
			Inmate:   "claude-code",
			Profile:  "default",
			Variable: "CLAUDE_CODE_OAUTH_TOKEN",
		},
		{
			Inmate:   "claude-code",
			Profile:  "work",
			Variable: "ANTHROPIC_API_KEY",
		},
	})
	want := "claude-code (CLAUDE_CODE_OAUTH_TOKEN), " +
		"claude-code/work (ANTHROPIC_API_KEY)"
	if got != want {
		t.Errorf("describeBrokerInmateCredentials = %q, want %q", got, want)
	}
}

func TestDescribeStatusInmates(t *testing.T) {
	t.Parallel()
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := root.Project(dir)
	if err != nil {
		t.Fatal(err)
	}
	current := &session.Session{
		Project:     project,
		InmateNames: []string{"claude-code", "opencode"},
	}
	if got := describeStatusInmates(current); got != "claude-code opencode" {
		t.Fatalf("without override = %q", got)
	}
	if err := project.SetInmateAuthProfile("claude-code", "work"); err != nil {
		t.Fatal(err)
	}
	if got := describeStatusInmates(current); got != "claude-code (work) opencode" {
		t.Fatalf("with override = %q", got)
	}
	current.InmateNames = []string{"claude-code:1.0.50", "opencode"}
	if got := describeStatusInmates(current); got != "claude-code:1.0.50 (work) opencode" {
		t.Fatalf("with pinned version and override = %q", got)
	}
}

func TestInmateAuthEndToEnd(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "work-repo")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := state.OpenRoot(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	created, err := vault.Create(root.VaultFile(), "secret-pass")
	if err != nil {
		t.Fatal(err)
	}
	created.Lock()

	harness := newTestCLI(t, testCLIOptions{
		RootDir: rootDir,
		WorkDir: projectDir,
		Env: map[string]string{
			"CLAUDE_CODE_OAUTH_TOKEN": "oauth-personal-value",
			"WORK_ANTHROPIC_KEY":      "sk-ant-work-value",
			"OAUTH_CLIENT_SECRET":     "top-secret-client",
		},
	})
	runWithPassphrase := func(args ...string) (string, error) {
		t.Helper()
		out, _, err := harness.runWithPassphrase(t, "secret-pass", args...)
		return out, err
	}

	output, err := runWithPassphrase("inmate", "auth", "set", "claude",
		"--from-environment", "CLAUDE_CODE_OAUTH_TOKEN")
	if err != nil {
		t.Fatalf("set default: %v", err)
	}
	if !strings.Contains(output,
		"saved claude-code credential (CLAUDE_CODE_OAUTH_TOKEN)") {
		t.Fatalf("set default output = %q", output)
	}

	output, err = runWithPassphrase("inmate", "auth", "set", "claude-code",
		"--profile", "work", "--variable", "ANTHROPIC_API_KEY",
		"--from-environment", "WORK_ANTHROPIC_KEY")
	if err != nil {
		t.Fatalf("set work: %v", err)
	}
	if !strings.Contains(output,
		"saved claude-code credential (ANTHROPIC_API_KEY, profile work)") {
		t.Fatalf("set work output = %q", output)
	}

	if _, err := runWithPassphrase("inmate", "auth", "use", "claude", "work"); err != nil {
		t.Fatalf("use work: %v", err)
	}
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := project.InmateAuthProfiles()
	if err != nil || profiles["claude-code"] != "work" {
		t.Fatalf("InmateAuthProfiles = %v, %v", profiles, err)
	}

	if _, err := runWithPassphrase("inmate", "auth", "use", "claude", "nonexistent"); err == nil {
		t.Fatal("use nonexistent succeeded, want error")
	}

	output, err = runWithPassphrase("inmate", "auth", "list", "--json")
	if err != nil {
		t.Fatalf("list --json: %v", err)
	}
	if strings.Contains(output, "oauth-personal-value") ||
		strings.Contains(output, "sk-ant-work-value") {
		t.Fatalf("list --json leaked a secret value: %s", output)
	}
	var listed []inmateCredentialJSON
	if err := json.Unmarshal([]byte(output), &listed); err != nil {
		t.Fatalf("list --json parse: %v (%s)", err, output)
	}
	if len(listed) != 2 || listed[0].Profile != "default" ||
		listed[1].Profile != "work" {
		t.Fatalf("listed = %+v", listed)
	}

	if _, _, err := harness.run(t, "inmate", "auth", "clear", "claude"); err != nil {
		t.Fatalf("clear: %v", err)
	}
	profiles, err = project.InmateAuthProfiles()
	if err != nil || len(profiles) != 0 {
		t.Fatalf("after clear: %v, %v", profiles, err)
	}

	output, err = runWithPassphrase("inmate", "auth", "rm", "claude-code",
		"--profile", "work")
	if err != nil {
		t.Fatalf("rm work: %v", err)
	}
	if !strings.Contains(output, "removed claude-code credentials (profile work)") {
		t.Fatalf("rm work output = %q", output)
	}

	_, err = runWithPassphrase("inmate", "auth", "set", "claude-code",
		"--profile", "oauth",
		"--variable", "CLAUDE_CODE_OAUTH_TOKEN",
		"--from-environment", "CLAUDE_CODE_OAUTH_TOKEN",
		"--token-url", "https://oauth2.example/token",
		"--client-id", "my-client-id",
		"--client-secret-from-environment", "OAUTH_CLIENT_SECRET")
	if err != nil {
		t.Fatalf("set oauth: %v", err)
	}
	output, err = runWithPassphrase("inmate", "auth", "list", "--json")
	if err != nil {
		t.Fatalf("list oauth --json: %v", err)
	}
	if strings.Contains(output, "top-secret-client") ||
		strings.Contains(output, "oauth-personal-value") {
		t.Fatalf("list --json leaked secrets: %s", output)
	}
	var oauthListed []inmateCredentialJSON
	if err := json.Unmarshal([]byte(output), &oauthListed); err != nil {
		t.Fatalf("list oauth --json parse: %v", err)
	}
	foundOAuth := false
	for _, item := range oauthListed {
		if item.Profile == "oauth" && item.OAuth &&
			item.TokenURL == "https://oauth2.example/token" {
			foundOAuth = true
		}
	}
	if !foundOAuth {
		t.Fatalf("oauth entry missing in %+v", oauthListed)
	}
}

func TestInmateAuthInBox(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newTestCLI(t, testCLIOptions{
		RootDir: stateDir,
		WorkDir: projectDir,
	})

	// Opting into in-box login does not require an initialized vault.
	if _, _, err := harness.run(t, "inmate", "auth", "in-box", "agy"); err != nil {
		t.Fatalf("inmate auth in-box: %v", err)
	}

	root, err := state.OpenRoot(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := project.InmateAuthProfiles()
	if err != nil || profiles["antigravity-cli"] != vault.InBoxInmateProfile {
		t.Fatalf("InmateAuthProfiles = %v, %v", profiles, err)
	}

	if _, _, err := harness.run(t, "inmate", "auth", "use", "agy", "in-box"); err == nil {
		t.Fatal("inmate auth use agy in-box succeeded, want error")
	}

	if _, _, err := harness.run(t, "inmate", "auth", "clear", "agy"); err != nil {
		t.Fatalf("inmate auth clear: %v", err)
	}
	profiles, err = project.InmateAuthProfiles()
	if err != nil || len(profiles) != 0 {
		t.Fatalf("after clear: %v, %v", profiles, err)
	}
}

func TestSecretAndInmateAuthResolveHostlessBoxFlagAndEnv(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	otherDir := t.TempDir()
	root, err := state.OpenRoot(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	hostless, err := root.NewHostlessProject("sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := hostless.SaveRecord(&state.ProjectRecord{
		Slug:          "sandbox",
		WorkspaceMode: state.WorkspaceModeHostless,
	}); err != nil {
		t.Fatal(err)
	}

	harness := newTestCLI(t, testCLIOptions{
		RootDir: stateDir,
		WorkDir: otherDir,
	})
	if _, _, err := harness.run(t,
		"inmate", "auth", "in-box", "--box", "sandbox", "agy"); err != nil {
		t.Fatalf("inmate auth in-box --box sandbox: %v", err)
	}
	profiles, err := hostless.InmateAuthProfiles()
	if err != nil || profiles["antigravity-cli"] != vault.InBoxInmateProfile {
		t.Fatalf("hostless profiles after --box = %v, %v", profiles, err)
	}

	harnessWithEnv := newTestCLI(t, testCLIOptions{
		RootDir: stateDir,
		WorkDir: otherDir,
		Env:     map[string]string{"PRISON_BOX": "sandbox"},
	})
	if _, _, err := harnessWithEnv.run(t, "inmate", "auth", "clear", "agy"); err != nil {
		t.Fatalf("inmate auth clear with PRISON_BOX: %v", err)
	}
	profiles, err = hostless.InmateAuthProfiles()
	if err != nil || len(profiles) != 0 {
		t.Fatalf("hostless profiles after PRISON_BOX clear = %v, %v",
			profiles, err)
	}

	if err := hostless.SetGrants([]string{"demo-secret"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := harness.run(t,
		"secret", "revoke", "--box", "sandbox", "demo-secret"); err != nil {
		t.Fatalf("secret revoke --box sandbox: %v", err)
	}
	grants, err := hostless.Grants()
	if err != nil || len(grants) != 0 {
		t.Fatalf("hostless grants after revoke = %v, %v", grants, err)
	}

	if _, _, err := harness.run(t,
		"secret", "log", "--all", "--box", "sandbox"); err == nil ||
		!strings.Contains(err.Error(), "cannot combine") {
		t.Fatalf("secret log --all --box = %v, want conflict error", err)
	}
}
