package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGlobalAndProjectInmatePluginsParsingAndResolution(t *testing.T) {
	globalPath := filepath.Join(t.TempDir(), "config.toml")
	globalContent := `
[prison]
inmates = ["claude-code"]

[inmates.claude-code]
marketplaces = ["owner/global-market"]
plugins = ["ponytail@global-market", "shared-plugin"]
`
	if err := os.WriteFile(globalPath, []byte(globalContent), 0o600); err != nil {
		t.Fatal(err)
	}
	global, err := LoadGlobal(globalPath)
	if err != nil {
		t.Fatalf("LoadGlobal: %v", err)
	}

	projectContent := `
[inmates.claude]
marketplaces = ["owner/global-market", "owner/project-market"]
plugins = ["shared-plugin", "project-only"]
`
	project, err := LoadProject("prison.toml", []byte(projectContent))
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}

	resolved := ResolveInmatePlugins(project, global, "claude-code", []string{"claude"})
	wantMarketplaces := []string{"owner/global-market", "owner/project-market"}
	if !slices.Equal(resolved.Marketplaces, wantMarketplaces) {
		t.Errorf("Marketplaces = %v, want %v", resolved.Marketplaces, wantMarketplaces)
	}
	wantPlugins := []string{"ponytail@global-market", "shared-plugin", "project-only"}
	if !slices.Equal(resolved.Plugins, wantPlugins) {
		t.Errorf("Plugins = %v, want %v", resolved.Plugins, wantPlugins)
	}
}

func TestInmatePluginsRejectsUnknownKeysAndInvalidValues(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "unknown key in inmate table",
			toml: "[inmates.claude-code]\nbogus = [\"x\"]\n",
			want: `unknown key "bogus" in [inmates.claude-code]`,
		},
		{
			name: "invalid inmate name",
			toml: "[inmates.Bad_Name]\nplugins = [\"x\"]\n",
			want: "inmate name",
		},
		{
			name: "empty plugin string",
			toml: "[inmates.claude-code]\nplugins = [\"   \"]\n",
			want: "must be a non-empty string",
		},
		{
			name: "control char in plugin string",
			toml: "[inmates.claude-code]\nplugins = [\"bad\\u001b[31m\"]\n",
			want: "control characters",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadProject("prison.toml", []byte(tc.toml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}
