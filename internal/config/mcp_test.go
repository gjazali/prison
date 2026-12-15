package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMCPServersParsingResolutionAndHelpers(t *testing.T) {
	globalPath := filepath.Join(t.TempDir(), "config.toml")
	globalTOML := `
[[mcp.servers]]
name = "linear"
url = "https://mcp.linear.app/mcp"
secret = "linear-token"
headers = { "X-Team" = "core" }

[[mcp.servers]]
name = "docs"
command = "npx"
args = ["-y", "@modelcontextprotocol/server-everything"]
env = { "LOG_LEVEL" = "info" }
secrets = ["docs-api"]
inmates = ["claude-code"]

[[mcp.servers]]
name = "disabled-global"
url = "https://disabled.example.com/mcp"
enabled = false
`
	if err := os.WriteFile(globalPath, []byte(globalTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	global, err := LoadGlobal(globalPath)
	if err != nil {
		t.Fatalf("LoadGlobal: %v", err)
	}

	projectTOML := `
[[mcp.servers]]
name = "linear"
url = "https://mcp.linear.app:8443/sse"
transport = "sse"
secret = "work-linear"

[[mcp.servers]]
name = "docs"
enabled = false

[[mcp.servers]]
name = "internal-route"
url = "http://my-api.route.prison.internal/mcp"
`
	project, err := LoadProject("prison.toml", []byte(projectTOML))
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}

	resolved := ResolveMCPServers(project, global)
	if len(resolved) != 2 {
		t.Fatalf("resolved = %+v, want 2 servers", resolved)
	}
	if resolved[0].Name != "linear" || resolved[0].Transport != "sse" || resolved[0].Secret != "work-linear" {
		t.Errorf("resolved[0] = %+v, want overridden linear", resolved[0])
	}
	if got := resolved[0].EgressHostPattern(); got != "mcp.linear.app:8443" {
		t.Errorf("EgressHostPattern = %q, want mcp.linear.app:8443", got)
	}
	if !slices.Equal(resolved[0].RequiredSecrets(), []string{"work-linear"}) {
		t.Errorf("RequiredSecrets = %v", resolved[0].RequiredSecrets())
	}
	if resolved[1].Name != "internal-route" {
		t.Errorf("resolved[1] = %+v, want internal-route", resolved[1])
	}
	if got := resolved[1].EgressHostPattern(); got != "" {
		t.Errorf("internal route EgressHostPattern = %q, want empty", got)
	}
}

func TestMCPServersValidationRejectsBadConfigs(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "unknown key in mcp server",
			toml: "[[mcp.servers]]\nname = \"a\"\nurl = \"https://example.com/mcp\"\nbogus = true\n",
			want: `unknown key "bogus" in [[mcp.servers]]`,
		},
		{
			name: "duplicate name",
			toml: "[[mcp.servers]]\nname = \"a\"\nurl = \"https://a.example.com\"\n[[mcp.servers]]\nname = \"a\"\nurl = \"https://b.example.com\"\n",
			want: "duplicate server name",
		},
		{
			name: "neither url nor command",
			toml: "[[mcp.servers]]\nname = \"a\"\n",
			want: "exactly one of `url` or `command`",
		},
		{
			name: "both url and command",
			toml: "[[mcp.servers]]\nname = \"a\"\nurl = \"https://a.example.com\"\ncommand = \"npx\"\n",
			want: "exactly one of `url` or `command`",
		},
		{
			name: "plain http non-route url",
			toml: "[[mcp.servers]]\nname = \"a\"\nurl = \"http://localhost:8080/mcp\"\n",
			want: "must use https://",
		},
		{
			name: "url with embedded credentials",
			toml: "[[mcp.servers]]\nname = \"a\"\nurl = \"https://user:pass@example.com/mcp\"\n",
			want: "must not contain credentials",
		},
		{
			name: "authorization header alongside secret",
			toml: "[[mcp.servers]]\nname = \"a\"\nurl = \"https://example.com/mcp\"\nsecret = \"tok\"\nheaders = { Authorization = \"Bearer raw\" }\n",
			want: "cannot be set alongside `secret`",
		},
		{
			name: "invalid transport",
			toml: "[[mcp.servers]]\nname = \"a\"\nurl = \"https://example.com/mcp\"\ntransport = \"ws\"\n",
			want: `must be "http" or "sse"`,
		},
		{
			name: "stdio with secret instead of secrets",
			toml: "[[mcp.servers]]\nname = \"a\"\ncommand = \"npx\"\nsecret = \"tok\"\n",
			want: "use `secrets = [...]`",
		},
		{
			name: "stdio with reserved env name",
			toml: "[[mcp.servers]]\nname = \"a\"\ncommand = \"npx\"\nenv = { PRISON_TOKEN = \"x\" }\n",
			want: "reserved by prison",
		},
		{
			name: "reserved secret name prison",
			toml: "[[mcp.servers]]\nname = \"a\"\nurl = \"https://example.com/mcp\"\nsecret = \"prison\"\n",
			want: "reserved for the broker",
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
