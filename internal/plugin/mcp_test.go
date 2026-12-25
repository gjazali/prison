package plugin

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/BurntSushi/toml"

	"prison/internal/config"
)

func TestParseManifestMCPValidationAndDefaults(t *testing.T) {
	base := `
[inmate]
name = "example"

[command]
run = "example"
`
	m, err := ParseManifest([]byte(base + "\n[mcp]\nfile = \"mcp.json\"\n"))
	if err != nil {
		t.Fatalf("ParseManifest default mcp: %v", err)
	}
	if m.MCP.Format != MCPFormatStandard || m.MCP.Key != "mcpServers" {
		t.Fatalf("MCP defaults = %+v, want standard/mcpServers", m.MCP)
	}

	m, err = ParseManifest([]byte(base + "\n[mcp]\nfile = \"opencode.json\"\nformat = \"opencode\"\n"))
	if err != nil {
		t.Fatalf("ParseManifest opencode mcp: %v", err)
	}
	if m.MCP.Key != "mcp" {
		t.Fatalf("opencode default key = %q, want mcp", m.MCP.Key)
	}

	m, err = ParseManifest([]byte(base + "\n[mcp]\nfile = \"config.toml\"\nformat = \"codex-toml\"\n"))
	if err != nil {
		t.Fatalf("ParseManifest codex mcp: %v", err)
	}
	if m.MCP.Key != "mcp_servers" {
		t.Fatalf("codex default key = %q, want mcp_servers", m.MCP.Key)
	}

	if _, err := ParseManifest([]byte(base + "\n[mcp]\nfile = \"mcp.json\"\nformat = \"bogus\"\n")); err == nil {
		t.Fatal("expected error for unknown mcp.format")
	}
	if _, err := ParseManifest([]byte(base + "\n[mcp]\nfile = \"../escape.json\"\n")); err == nil {
		t.Fatal("expected error for escaping mcp.file")
	}
}

func TestReconcileMCPAllJSONFormatsAndLifecycle(t *testing.T) {
	remote := config.MCPServer{
		Name:      "linear",
		URL:       "https://mcp.linear.app/mcp",
		Transport: config.MCPTransportHTTP,
		Headers:   map[string]string{"X-Team": "core"},
	}
	stdio := config.MCPServer{
		Name:    "docs",
		Command: "npx",
		Args:    []string{"-y", "@modelcontextprotocol/server-everything"},
		Env:     map[string]string{"LOG_LEVEL": "info"},
	}
	servers := []config.MCPServer{remote, stdio}

	t.Run("claude preserves unrelated keys and manual servers", func(t *testing.T) {
		persisted := t.TempDir()
		write(t, filepath.Join(persisted, ".claude.json"), `{
  "customApiKeyResponses": {"approved": ["tail"]},
  "mcpServers": {
    "manual": {"type": "stdio", "command": "my-tool"}
  }
}`)
		inmate := &Inmate{
			Name: "claude-code",
			Manifest: Manifest{
				MCP: &MCPTable{File: ".claude.json", Key: "mcpServers", Format: MCPFormatClaude},
			},
		}
		managed, err := ReconcileMCP(inmate, persisted, servers, nil)
		if err != nil {
			t.Fatalf("ReconcileMCP: %v", err)
		}
		if !slices.Equal(managed, []string{"linear", "docs"}) {
			t.Fatalf("managed = %v", managed)
		}
		doc := readJSON(t, filepath.Join(persisted, ".claude.json"))
		if _, ok := doc["customApiKeyResponses"]; !ok {
			t.Fatalf("customApiKeyResponses lost: %v", doc)
		}
		mcpMap := doc["mcpServers"].(map[string]any)
		if _, ok := mcpMap["manual"]; !ok {
			t.Fatalf("manual server lost: %v", mcpMap)
		}
		lin := mcpMap["linear"].(map[string]any)
		if lin["type"] != "http" || lin["url"] != "https://mcp.linear.app/mcp" {
			t.Errorf("linear = %v", lin)
		}
		d := mcpMap["docs"].(map[string]any)
		if d["type"] != "stdio" || d["command"] != "npx" {
			t.Errorf("docs = %v", d)
		}

		// Remove linear, keep docs; manual still survives.
		managed, err = ReconcileMCP(inmate, persisted, []config.MCPServer{stdio}, managed)
		if err != nil {
			t.Fatalf("ReconcileMCP remove: %v", err)
		}
		if !slices.Equal(managed, []string{"docs"}) {
			t.Fatalf("managed after remove = %v", managed)
		}
		doc = readJSON(t, filepath.Join(persisted, ".claude.json"))
		mcpMap = doc["mcpServers"].(map[string]any)
		if _, present := mcpMap["linear"]; present {
			t.Fatalf("stale managed server linear survived: %v", mcpMap)
		}
		if _, ok := mcpMap["manual"]; !ok {
			t.Fatalf("manual server lost after remove: %v", mcpMap)
		}
		if _, ok := mcpMap["docs"]; !ok {
			t.Fatalf("docs missing after remove: %v", mcpMap)
		}
	})

	t.Run("copilot", func(t *testing.T) {
		persisted := t.TempDir()
		inmate := &Inmate{
			Name: "copilot-cli",
			Manifest: Manifest{
				MCP: &MCPTable{File: "mcp-config.json", Key: "mcpServers", Format: MCPFormatCopilot},
			},
		}
		if _, err := ReconcileMCP(inmate, persisted, servers, nil); err != nil {
			t.Fatalf("ReconcileMCP copilot: %v", err)
		}
		doc := readJSON(t, filepath.Join(persisted, "mcp-config.json"))
		mcpMap := doc["mcpServers"].(map[string]any)
		d := mcpMap["docs"].(map[string]any)
		if d["type"] != "local" {
			t.Errorf("copilot stdio type = %v, want local", d["type"])
		}
		if got := toStringSlice(t, d["tools"]); !slices.Equal(got, []string{"*"}) {
			t.Errorf("copilot tools = %v, want [*]", got)
		}
	})

	t.Run("opencode", func(t *testing.T) {
		persisted := t.TempDir()
		inmate := &Inmate{
			Name: "opencode",
			Manifest: Manifest{
				MCP: &MCPTable{File: "opencode.json", Key: "mcp", Format: MCPFormatOpenCode},
			},
		}
		if _, err := ReconcileMCP(inmate, persisted, servers, nil); err != nil {
			t.Fatalf("ReconcileMCP opencode: %v", err)
		}
		doc := readJSON(t, filepath.Join(persisted, "opencode.json"))
		mcpMap := doc["mcp"].(map[string]any)
		lin := mcpMap["linear"].(map[string]any)
		if lin["type"] != "remote" || lin["enabled"] != true {
			t.Errorf("opencode remote = %v", lin)
		}
		d := mcpMap["docs"].(map[string]any)
		if d["type"] != "local" || d["enabled"] != true {
			t.Errorf("opencode local = %v", d)
		}
		cmd := toStringSlice(t, d["command"])
		if !slices.Equal(cmd, []string{"npx", "-y", "@modelcontextprotocol/server-everything"}) {
			t.Errorf("opencode command = %v", cmd)
		}
		if _, ok := d["environment"].(map[string]any); !ok {
			t.Errorf("opencode environment = %v", d["environment"])
		}
	})

	t.Run("standard (antigravity/cursor/kiro)", func(t *testing.T) {
		persisted := t.TempDir()
		inmate := &Inmate{
			Name: "antigravity-cli",
			Manifest: Manifest{
				MCP: &MCPTable{File: "config/mcp_config.json", Key: "mcpServers", Format: MCPFormatStandard},
			},
		}
		sseServer := config.MCPServer{
			Name:      "events",
			URL:       "https://events.example.com/sse",
			Transport: config.MCPTransportSSE,
		}
		if _, err := ReconcileMCP(inmate, persisted, append(servers, sseServer), nil); err != nil {
			t.Fatalf("ReconcileMCP standard: %v", err)
		}
		doc := readJSON(t, filepath.Join(persisted, "config", "mcp_config.json"))
		mcpMap := doc["mcpServers"].(map[string]any)
		lin := mcpMap["linear"].(map[string]any)
		if lin["url"] != "https://mcp.linear.app/mcp" {
			t.Errorf("standard linear = %v", lin)
		}
		if _, hasType := lin["type"]; hasType {
			t.Errorf("standard http should omit type: %v", lin)
		}
		events := mcpMap["events"].(map[string]any)
		if events["type"] != config.MCPTransportSSE {
			t.Errorf("standard sse type = %v, want sse", events["type"])
		}
	})
}

func TestReconcileMCPCodexTOMLPreservesExistingSettingsAndManualServers(t *testing.T) {
	persisted := t.TempDir()
	write(t, filepath.Join(persisted, "config.toml"), `model = "o3"

[mcp_servers.manual]
command = "my-local-mcp"
`)
	inmate := &Inmate{
		Name: "codex",
		Manifest: Manifest{
			MCP: &MCPTable{File: "config.toml", Key: "mcp_servers", Format: MCPFormatCodexTOML},
		},
	}
	servers := []config.MCPServer{
		{
			Name:    "linear",
			URL:     "https://mcp.linear.app/mcp",
			Headers: map[string]string{"X-Team": "core"},
		},
		{
			Name:    "docs",
			Command: "npx",
			Args:    []string{"-y", "@modelcontextprotocol/server-everything"},
			Env:     map[string]string{"LOG_LEVEL": "info"},
		},
	}

	managed, err := ReconcileMCP(inmate, persisted, servers, nil)
	if err != nil {
		t.Fatalf("ReconcileMCP codex: %v", err)
	}
	if !slices.Equal(managed, []string{"linear", "docs"}) {
		t.Fatalf("managed = %v", managed)
	}

	data, err := os.ReadFile(filepath.Join(persisted, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if _, err := toml.Decode(string(data), &parsed); err != nil {
		t.Fatalf("decode config.toml: %v\n%s", err, data)
	}
	if parsed["model"] != "o3" {
		t.Errorf("model = %v, want o3 preserved", parsed["model"])
	}
	mcpMap := parsed["mcp_servers"].(map[string]any)
	if _, ok := mcpMap["manual"]; !ok {
		t.Errorf("manual server lost: %v", mcpMap)
	}
	lin := mcpMap["linear"].(map[string]any)
	if lin["url"] != "https://mcp.linear.app/mcp" {
		t.Errorf("codex linear = %v", lin)
	}
	if _, ok := lin["http_headers"].(map[string]any); !ok {
		t.Errorf("codex http_headers = %v", lin["http_headers"])
	}

	// Remove all managed servers: manual server and model still survive.
	managed, err = ReconcileMCP(inmate, persisted, nil, managed)
	if err != nil {
		t.Fatalf("ReconcileMCP codex remove: %v", err)
	}
	if len(managed) != 0 {
		t.Fatalf("managed = %v, want empty", managed)
	}
	data, err = os.ReadFile(filepath.Join(persisted, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	parsed = map[string]any{}
	if _, err := toml.Decode(string(data), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["model"] != "o3" {
		t.Errorf("model lost after remove: %v", parsed)
	}
	mcpMap = parsed["mcp_servers"].(map[string]any)
	if _, ok := mcpMap["manual"]; !ok || len(mcpMap) != 1 {
		t.Errorf("mcp_servers after remove = %v, want only manual", mcpMap)
	}
}

func TestReconcileMCPRefusesSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	persisted := filepath.Join(base, "persisted")
	outside := filepath.Join(base, "outside.json")
	write(t, outside, "{}\n")
	if err := os.MkdirAll(persisted, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "outside.json"), filepath.Join(persisted, "mcp.json")); err != nil {
		t.Fatal(err)
	}
	inmate := &Inmate{
		Name: "cursor-cli",
		Manifest: Manifest{
			MCP: &MCPTable{File: "mcp.json", Key: "mcpServers", Format: MCPFormatStandard},
		},
	}
	_, err := ReconcileMCP(inmate, persisted, []config.MCPServer{{Name: "a", URL: "https://example.com/mcp"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "escapes") && !strings.Contains(err.Error(), "cannot") {
		t.Fatalf("err = %v, want symlink escape refusal", err)
	}
}

func TestReconcileMCPRejectsNonRegularTarget(t *testing.T) {
	server := config.MCPServer{Name: "a", URL: "https://example.com/mcp"}
	cases := []struct {
		name   string
		file   string
		key    string
		format string
	}{
		{name: "json", file: "mcp.json", key: "mcpServers", format: MCPFormatStandard},
		{name: "toml", file: "config.toml", key: "mcp_servers", format: MCPFormatCodexTOML},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			persisted := t.TempDir()
			if err := syscall.Mkfifo(filepath.Join(persisted, tc.file), 0o600); err != nil {
				t.Fatalf("Mkfifo: %v", err)
			}
			inmate := &Inmate{
				Name: "demo",
				Manifest: Manifest{
					MCP: &MCPTable{File: tc.file, Key: tc.key, Format: tc.format},
				},
			}
			_, err := ReconcileMCP(inmate, persisted, []config.MCPServer{server}, nil)
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("ReconcileMCP(FIFO) = %v, want not a regular file", err)
			}
		})
	}
}
