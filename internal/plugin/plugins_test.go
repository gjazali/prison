package plugin

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseManifestPluginsValidation(t *testing.T) {
	base := `
[inmate]
name = "example"

[command]
run = "example"
`
	validCases := []struct {
		name  string
		extra string
	}{
		{
			name: "command with marketplace",
			extra: `
[plugins]
marketplace_command = "example marketplace add ${marketplace}"
install_command = "example plugin install ${plugin}"
`,
		},
		{
			name: "command only",
			extra: `
[plugins]
install_command = "example plugin install ${plugin}"
`,
		},
		{
			name: "json file and path",
			extra: `
[plugins]
json_file = "opencode.json"
json_path = "plugin"
`,
		},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			manifest, err := ParseManifest([]byte(base + tc.extra))
			if err != nil {
				t.Fatalf("ParseManifest: %v", err)
			}
			if manifest.Plugins == nil {
				t.Fatal("manifest.Plugins = nil, want populated")
			}
		})
	}

	invalidCases := []struct {
		name  string
		extra string
		want  string
	}{
		{
			name:  "empty plugins table",
			extra: "\n[plugins]\n",
			want:  "install_command or json_file",
		},
		{
			name: "missing plugin placeholder",
			extra: `
[plugins]
install_command = "example install"
`,
			want: "${plugin}",
		},
		{
			name: "missing marketplace placeholder",
			extra: `
[plugins]
marketplace_command = "example marketplace"
install_command = "example install ${plugin}"
`,
			want: "${marketplace}",
		},
		{
			name: "marketplace without install_command",
			extra: `
[plugins]
marketplace_command = "example marketplace ${marketplace}"
`,
			want: "plugins.install_command",
		},
		{
			name: "combines command and json",
			extra: `
[plugins]
install_command = "example install ${plugin}"
json_file = "opencode.json"
json_path = "plugin"
`,
			want: "cannot combine",
		},
		{
			name: "json_file without json_path",
			extra: `
[plugins]
json_file = "opencode.json"
`,
			want: "plugins.json_path",
		},
		{
			name: "escaping json_file",
			extra: `
[plugins]
json_file = "../escape.json"
json_path = "plugin"
`,
			want: "must not contain",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseManifest([]byte(base + tc.extra))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestFormatPluginCommandsShellQuotesArguments(t *testing.T) {
	inmate := &Inmate{
		Name: "claude-code",
		Manifest: Manifest{
			Plugins: &PluginsTable{
				MarketplaceCommand: "claude plugin marketplace add ${marketplace}",
				InstallCommand:     "claude plugin install ${plugin}",
			},
		},
	}

	cmd, err := FormatMarketplaceCommand(inmate, "owner/repo")
	if err != nil {
		t.Fatalf("FormatMarketplaceCommand: %v", err)
	}
	if cmd != "claude plugin marketplace add 'owner/repo'" {
		t.Errorf("cmd = %q", cmd)
	}

	// Single quotes and shell metacharacters are safely neutralized.
	cmd, err = FormatPluginInstallCommand(inmate, "a'b$(rm -rf /);echo")
	if err != nil {
		t.Fatalf("FormatPluginInstallCommand: %v", err)
	}
	want := `claude plugin install 'a'\''b$(rm -rf /);echo'`
	if cmd != want {
		t.Errorf("cmd = %q, want %q", cmd, want)
	}

	if _, err := FormatPluginInstallCommand(inmate, "bad\nline"); err == nil {
		t.Fatal("expected error for newline in plugin spec")
	}
}

func TestReconcileJSONPluginsPreservesManualEntries(t *testing.T) {
	persisted := t.TempDir()
	inmate := &Inmate{
		Name: "opencode",
		Manifest: Manifest{
			Plugins: &PluginsTable{
				JSONFile: "opencode.json",
				JSONPath: "plugin",
			},
		},
	}

	// Pre-existing manual plugin and model config.
	write(t, filepath.Join(persisted, "opencode.json"), `{
  "model": "gpt-5",
  "plugin": ["manual-plugin"]
}`)

	managed, err := ReconcileJSONPlugins(inmate, persisted, []string{"pkg-a", "pkg-b"}, nil)
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if !slices.Equal(managed, []string{"pkg-a", "pkg-b"}) {
		t.Fatalf("managed = %v", managed)
	}
	doc := readJSON(t, filepath.Join(persisted, "opencode.json"))
	if doc["model"] != "gpt-5" {
		t.Errorf("model lost: %v", doc)
	}
	if got := toStringSlice(t, doc["plugin"]); !slices.Equal(got, []string{"manual-plugin", "pkg-a", "pkg-b"}) {
		t.Errorf("plugin = %v, want [manual-plugin pkg-a pkg-b]", got)
	}

	// Update desired list: drop pkg-a, add pkg-c; manual-plugin stays.
	managed, err = ReconcileJSONPlugins(inmate, persisted, []string{"pkg-b", "pkg-c"}, managed)
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if !slices.Equal(managed, []string{"pkg-b", "pkg-c"}) {
		t.Fatalf("managed = %v", managed)
	}
	doc = readJSON(t, filepath.Join(persisted, "opencode.json"))
	if got := toStringSlice(t, doc["plugin"]); !slices.Equal(got, []string{"manual-plugin", "pkg-b", "pkg-c"}) {
		t.Errorf("plugin = %v, want [manual-plugin pkg-b pkg-c]", got)
	}

	// Remove all managed plugins: manual-plugin still survives.
	managed, err = ReconcileJSONPlugins(inmate, persisted, nil, managed)
	if err != nil {
		t.Fatalf("third reconcile: %v", err)
	}
	if len(managed) != 0 {
		t.Fatalf("managed = %v, want empty", managed)
	}
	doc = readJSON(t, filepath.Join(persisted, "opencode.json"))
	if got := toStringSlice(t, doc["plugin"]); !slices.Equal(got, []string{"manual-plugin"}) {
		t.Errorf("plugin = %v, want [manual-plugin]", got)
	}
}

func TestReconcileJSONPluginsPreservesMalformedJSON(t *testing.T) {
	persisted := t.TempDir()
	broken := "{not json\n"
	write(t, filepath.Join(persisted, "opencode.json"), broken)
	inmate := &Inmate{
		Name: "opencode",
		Manifest: Manifest{
			Plugins: &PluginsTable{JSONFile: "opencode.json", JSONPath: "plugin"},
		},
	}
	if _, err := ReconcileJSONPlugins(inmate, persisted, []string{"pkg-a"}, nil); err == nil {
		t.Fatal("ReconcileJSONPlugins = nil, want error for malformed JSON")
	}
	got, err := os.ReadFile(filepath.Join(persisted, "opencode.json"))
	if err != nil || string(got) != broken {
		t.Fatalf("opencode.json = %q, %v, want untouched %q", got, err, broken)
	}
}

func toStringSlice(t *testing.T, raw any) []string {
	t.Helper()
	items, ok := raw.([]any)
	if !ok {
		t.Fatalf("value = %T, want []any", raw)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			t.Fatalf("element = %T, want string", item)
		}
		out = append(out, text)
	}
	return out
}
