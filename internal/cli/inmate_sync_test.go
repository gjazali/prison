package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/state"
	"prison/internal/vault"
)

func TestInmateSyncFlags(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newTestCLI(t, testCLIOptions{
		RootDir: stateDir,
		WorkDir: projectDir,
		Env:     map[string]string{"PRISON_INMATES": "claude-code"},
	})

	for _, args := range [][]string{
		{"inmate", "sync"},
		{"inmate", "sync", "--all", "claude-code"},
	} {
		if _, _, err := harness.run(t, args...); err == nil {
			t.Errorf("args %v: Execute = nil, want error", args)
		}
	}
}

func TestInmateSyncNoEnabledInmates(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newTestCLI(t, testCLIOptions{
		RootDir: stateDir,
		WorkDir: projectDir,
		Env:     map[string]string{"PRISON_INMATES": ""},
	})

	out, _, err := harness.run(t, "inmate", "sync", "--all")
	if err != nil {
		t.Fatalf("inmate sync --all: %v", err)
	}
	if !strings.Contains(out, "no inmates enabled in this project") {
		t.Fatalf("output = %q, want no inmates message", out)
	}
}

func TestInmateSyncAllAndSingleInmateWithMirroring(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newTestCLI(t, testCLIOptions{
		RootDir: stateDir,
		WorkDir: projectDir,
		HomeDir: homeDir,
		Env:     map[string]string{"PRISON_INMATES": "claude-code opencode"},
	})

	// Populate host configs for both claude-code and opencode.
	writeTestFile(t, filepath.Join(homeDir, ".claude", "CLAUDE.md"), "v1\n")
	writeTestFile(t, filepath.Join(homeDir, ".claude", "skills", "keep", "SKILL.md"), "keep\n")
	writeTestFile(t, filepath.Join(homeDir, ".claude", "settings.json"), `{"model": "opus", "hooks": {}}`)
	writeTestFile(t, filepath.Join(homeDir, ".config", "opencode", "AGENTS.md"), "agents v1\n")
	writeTestFile(t, filepath.Join(homeDir, ".config", "opencode", "opencode.json"), `{"model": "gpt-5"}`)

	// Sync all enabled inmates.
	out, _, err := harness.run(t, "inmate", "sync", "--all")
	if err != nil {
		t.Fatalf("inmate sync --all: %v", err)
	}
	if !strings.Contains(out, "claude-code: synced") ||
		!strings.Contains(out, "opencode: synced") {
		t.Fatalf("output = %q, want both inmates synced", out)
	}

	root, err := state.OpenRoot(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	claudeHome := filepath.Join(project.HomeDir("claude-code"), ".claude")
	opencodeHome := filepath.Join(project.HomeDir("opencode"), ".config", "opencode")

	// Add stale file in claude persisted home and update both host configs.
	writeTestFile(t, filepath.Join(claudeHome, "skills", "stale", "SKILL.md"), "stale\n")
	writeTestFile(t, filepath.Join(homeDir, ".claude", "CLAUDE.md"), "v2\n")
	writeTestFile(t, filepath.Join(homeDir, ".config", "opencode", "AGENTS.md"), "agents v2\n")

	// Sync only claude via alias; opencode should remain untouched.
	out, _, err = harness.run(t, "inmate", "sync", "claude")
	if err != nil {
		t.Fatalf("inmate sync claude: %v", err)
	}
	if !strings.Contains(out, "claude-code: synced") ||
		!strings.Contains(out, "removed skills/stale/") {
		t.Fatalf("output = %q, want synced and removed skills/stale/", out)
	}
	if strings.Contains(out, "opencode:") {
		t.Fatalf("output = %q, should not include opencode", out)
	}

	gotClaude, err := os.ReadFile(filepath.Join(claudeHome, "CLAUDE.md"))
	if err != nil || string(gotClaude) != "v2\n" {
		t.Fatalf("claude CLAUDE.md = %q, %v", gotClaude, err)
	}
	if _, err := os.Stat(filepath.Join(claudeHome, "skills", "stale")); !os.IsNotExist(err) {
		t.Fatalf("stale skill still exists (err=%v)", err)
	}
	gotOpencode, err := os.ReadFile(filepath.Join(opencodeHome, "AGENTS.md"))
	if err != nil || string(gotOpencode) != "agents v1\n" {
		t.Fatalf("opencode AGENTS.md = %q, %v, want v1 untouched",
			gotOpencode, err)
	}
}

func TestInmateSyncErrorsForDisabledOrUnknownInmate(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newTestCLI(t, testCLIOptions{
		RootDir: stateDir,
		WorkDir: projectDir,
		Env:     map[string]string{"PRISON_INMATES": "claude-code"},
	})

	if _, _, err := harness.run(t, "inmate", "sync", "opencode"); err == nil ||
		!strings.Contains(err.Error(), "not enabled in this project") {
		t.Fatalf("disabled inmate err = %v, want not enabled error", err)
	}

	if _, _, err := harness.run(t, "inmate", "sync", "does-not-exist"); err == nil ||
		!strings.Contains(err.Error(), "no inmate called") {
		t.Fatalf("unknown inmate err = %v, want unknown inmate error", err)
	}
}

func TestInmateSyncRespectsInBoxAuthMode(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newTestCLI(t, testCLIOptions{
		RootDir: stateDir,
		WorkDir: projectDir,
		HomeDir: homeDir,
		Env:     map[string]string{"PRISON_INMATES": "antigravity-cli"},
	})

	writeTestFile(t,
		filepath.Join(homeDir, ".gemini", "antigravity-cli", "settings.json"),
		`{"colorScheme": "dark"}`)

	root, err := state.OpenRoot(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := project.SetInmateAuthProfile(
		"antigravity-cli", vault.InBoxInmateProfile); err != nil {
		t.Fatal(err)
	}

	if _, _, err := harness.run(t, "inmate", "sync", "agy"); err != nil {
		t.Fatalf("inmate sync agy: %v", err)
	}

	settingsPath := filepath.Join(
		project.HomeDir("antigravity-cli"),
		".gemini", "antigravity-cli", "settings.json")
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["colorScheme"] != "dark" {
		t.Fatalf("settings = %v, want colorScheme=dark", doc)
	}
	if _, present := doc["modelProvider"]; present {
		t.Fatalf("settings = %v, should not set modelProvider in in-box mode",
			doc)
	}
}

func TestInmateDefaultsCommandAndSyncOverlay(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newTestCLI(t, testCLIOptions{
		RootDir: stateDir,
		WorkDir: projectDir,
		HomeDir: homeDir,
		Env:     map[string]string{"PRISON_INMATES": "claude-code"},
	})

	writeTestFile(t, filepath.Join(homeDir, ".claude", "settings.json"),
		`{"model": "opus", "theme": "light"}`)
	writeTestFile(t, filepath.Join(stateDir, "defaults", "claude-code", "settings.json"),
		`{"theme": "dark"}`)
	writeTestFile(t, filepath.Join(stateDir, "defaults", "claude-code", "skills", "global", "SKILL.md"),
		"global skill\n")

	out, _, err := harness.run(t, "inmate", "defaults", "claude")
	if err != nil {
		t.Fatalf("inmate defaults claude: %v", err)
	}
	if !strings.Contains(out, "settings.json") ||
		!strings.Contains(out, "skills/global/SKILL.md") {
		t.Fatalf("defaults output = %q", out)
	}

	if _, _, err := harness.run(t, "inmate", "sync", "claude"); err != nil {
		t.Fatalf("inmate sync claude: %v", err)
	}

	root, err := state.OpenRoot(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	claudeHome := filepath.Join(project.HomeDir("claude-code"), ".claude")
	data, err := os.ReadFile(filepath.Join(claudeHome, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	if settings["model"] != "opus" || settings["theme"] != "dark" {
		t.Fatalf("settings = %v, want model=opus theme=dark", settings)
	}
	skill, err := os.ReadFile(
		filepath.Join(claudeHome, "skills", "global", "SKILL.md"))
	if err != nil || string(skill) != "global skill\n" {
		t.Fatalf("skill = %q, %v", skill, err)
	}
}

func TestInmateShowAndSyncRendersMCPAndPlugins(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newTestCLI(t, testCLIOptions{
		RootDir: stateDir,
		WorkDir: projectDir,
		HomeDir: homeDir,
		Env: map[string]string{
			"PRISON_INMATES": "claude-code opencode antigravity-cli codex",
		},
	})

	// Global config declares an OpenCode plugin and a remote MCP server.
	writeTestFile(t, filepath.Join(stateDir, "config.toml"), `
[inmates.opencode]
plugins = ["opencode-awesome"]

[[mcp.servers]]
name = "linear"
url = "https://mcp.linear.app/mcp"
secret = "linear-token"
`)

	out, _, err := harness.run(t, "inmate", "show", "claude-code")
	if err != nil {
		t.Fatalf("inmate show claude-code: %v", err)
	}
	if !strings.Contains(out, "claude plugin install ${plugin}") ||
		!strings.Contains(out, ".claude.json (mcpServers, claude)") {
		t.Fatalf("inmate show output = %q", out)
	}

	if _, _, err := harness.run(t, "inmate", "sync", "--all"); err != nil {
		t.Fatalf("inmate sync --all: %v", err)
	}

	root, err := state.OpenRoot(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}

	// Verify MCP was rendered into Claude, OpenCode, Antigravity, and Codex.
	for _, rel := range []string{
		filepath.Join("claude-code", ".claude", ".claude.json"),
		filepath.Join("opencode", ".config", "opencode", "opencode.json"),
		filepath.Join("antigravity-cli", ".gemini", "config", "mcp_config.json"),
		filepath.Join("codex", ".codex", "config.toml"),
	} {
		data, err := os.ReadFile(filepath.Join(project.HomesDir(), rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if !strings.Contains(string(data), "https://mcp.linear.app/mcp") {
			t.Errorf("%s = %q, want linear MCP URL", rel, string(data))
		}
	}
	ocData, err := os.ReadFile(filepath.Join(
		project.HomesDir(), "opencode", ".config", "opencode", "opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ocData), "opencode-awesome") {
		t.Errorf("opencode.json = %q, want opencode-awesome plugin",
			string(ocData))
	}
}
