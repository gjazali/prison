package prison

import (
	"io/fs"
	"path"
	"strings"
	"testing"

	"prison/internal/plugin"
)

func TestBundledInmateManifestsParse(t *testing.T) {
	entries, err := fs.ReadDir(Assets, BundledInmatesDir)
	if err != nil {
		t.Fatalf("read %s: %v", BundledInmatesDir, err)
	}
	found := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		found++
		manifestPath := path.Join(
			BundledInmatesDir, entry.Name(), plugin.ManifestFileName)
		data, err := fs.ReadFile(Assets, manifestPath)
		if err != nil {
			t.Errorf("read %s: %v", manifestPath, err)
			continue
		}
		manifest, err := plugin.ParseManifest(data)
		if err != nil {
			t.Errorf("%s: %v", manifestPath, err)
			continue
		}
		if manifest.Inmate.Name != entry.Name() {
			t.Errorf("%s: Inmate.Name = %q, want %q",
				manifestPath, manifest.Inmate.Name, entry.Name())
		}
		if manifest.MCP == nil {
			t.Errorf("%s: missing [mcp] table", manifestPath)
		}
		if (entry.Name() == "claude-code" || entry.Name() == "opencode") && manifest.Plugins == nil {
			t.Errorf("%s: missing [plugins] table", manifestPath)
		}
	}
	if found == 0 {
		t.Fatalf("%s has no inmate directories", BundledInmatesDir)
	}
}

func TestBaseImageContextCarriesDockerfile(t *testing.T) {
	dockerfilePath := path.Join(BaseImageDir, "Dockerfile")
	data, err := fs.ReadFile(Assets, dockerfilePath)
	if err != nil {
		t.Fatalf("read %s: %v", dockerfilePath, err)
	}
	entrypoint := `ENTRYPOINT ["/usr/local/bin/` + GuestBinaryName + `", "init"]`
	if !strings.Contains(string(data), entrypoint) {
		t.Errorf("%s does not contain %s", dockerfilePath, entrypoint)
	}
}

func TestBundledInmatesAndAliases(t *testing.T) {
	bundled, err := fs.Sub(Assets, BundledInmatesDir)
	if err != nil {
		t.Fatalf("sub %s: %v", BundledInmatesDir, err)
	}
	registry := plugin.NewRegistry(bundled, "", "")

	cases := []struct {
		name    string
		lookups []string
	}{
		{name: "antigravity-cli", lookups: []string{"antigravity-cli", "agy"}},
		{name: "claude-code", lookups: []string{"claude-code", "claude"}},
		{name: "codex", lookups: []string{"codex"}},
		{name: "copilot-cli", lookups: []string{"copilot-cli", "copilot"}},
		{name: "cursor-cli", lookups: []string{"cursor-cli", "cursor-agent", "agent"}},
		{name: "kiro-cli", lookups: []string{"kiro-cli", "kiro"}},
		{name: "opencode", lookups: []string{"opencode"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, lookup := range tc.lookups {
				inmate, err := registry.Get(lookup)
				if err != nil {
					t.Fatalf("registry.Get(%q): %v", lookup, err)
				}
				if inmate.Name != tc.name {
					t.Errorf("registry.Get(%q).Name = %q, want %s", lookup, inmate.Name, tc.name)
				}
			}
			dockerfilePath := path.Join(BundledInmatesDir, tc.name, "Dockerfile")
			if _, err := fs.ReadFile(Assets, dockerfilePath); err != nil {
				t.Fatalf("read %s: %v", dockerfilePath, err)
			}
		})
	}
}
