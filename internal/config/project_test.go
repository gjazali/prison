package config

import (
	"os"
	"strings"
	"testing"
)

func loadProjectFile(t *testing.T, path string) (*Project, error) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return LoadProject(path, content)
}

func TestLoadProjectAccepts(t *testing.T) {
	path := writeConfigFile(t, "prison.toml", `
[prison]
inmates = ["claude"]

[box]
cpus = 8
memory = "16G"
workspace = "hostless"
disk = "128G"
ports = [3000, 5173]
sudo = true
shadow = ["build/", "node_modules"]

[setup]
commands = ["npm ci", "npm run build"]

[checkpoint]
ignore = ["*.log", "data/"]

[egress]
hosts = ["api.example.com", "*.example.com:8081"]

[secrets]
require = ["stripe", "commit-key"]

[environment]
RAILS_ENV = "development"
PORT = 3000
RATIO = 0.75
DEBUG = true
`)
	project, err := loadProjectFile(t, path)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if project.Box.CPUs == nil || *project.Box.CPUs != 8 {
		t.Errorf("cpus = %v, want 8", project.Box.CPUs)
	}
	if project.Box.Memory == nil || *project.Box.Memory != "16G" {
		t.Errorf("memory = %v, want 16G", project.Box.Memory)
	}
	if project.Box.Workspace == nil || *project.Box.Workspace != "hostless" {
		t.Errorf("workspace = %v, want hostless", project.Box.Workspace)
	}
	if project.Box.Disk == nil || *project.Box.Disk != "128G" {
		t.Errorf("disk = %v, want 128G", project.Box.Disk)
	}
	if project.Box.Ports == nil || len(*project.Box.Ports) != 2 {
		t.Errorf("ports = %v, want two of them", project.Box.Ports)
	}
	if project.Box.Sudo == nil || !*project.Box.Sudo {
		t.Errorf("sudo = %v, want true", project.Box.Sudo)
	}
	if strings.Join(project.Box.Shadow, ",") != "build,node_modules" {
		t.Errorf("shadow = %v, want the slashes trimmed", project.Box.Shadow)
	}
	if strings.Join(project.Egress.Hosts, ",") !=
		"api.example.com,*.example.com:8081" {
		t.Errorf("hosts = %v, want them as written", project.Egress.Hosts)
	}
	wanted := map[string]string{
		"RAILS_ENV": "development", "PORT": "3000", "RATIO": "0.75", "DEBUG": "true",
	}
	for name, value := range wanted {
		if project.Environment[name] != value {
			t.Errorf("environment %s = %q, want %q",
				name, project.Environment[name], value)
		}
	}
}

func TestLoadProjectRules(t *testing.T) {
	cases := []struct {
		rule   string
		accept string
		reject string
	}{
		{
			"inmate names",
			"[prison]\ninmates = [\"claude\"]\n",
			"[prison]\ninmates = [\"Claude\"]\n",
		},
		{
			"inmate version pins",
			"[prison]\ninmates = [\"claude-code:1.0.50\", \"opencode:v0.2.3-beta.1\"]\n",
			"[prison]\ninmates = [\"claude-code:\"]\n",
		},
		{
			"inmate version rejects traversal",
			"[prison]\ninmates = [\"claude-code:1.0.50\"]\n",
			"[prison]\ninmates = [\"claude-code:1..2\"]\n",
		},
		{
			"cpu count",
			"[box]\ncpus = 32\n",
			"[box]\ncpus = 33\n",
		},
		{
			"memory size",
			"[box]\nmemory = \"512M\"\n",
			"[box]\nmemory = \"512\"\n",
		},
		{
			"workspace mode",
			"[box]\nworkspace = \"hostless\"\n",
			"[box]\nworkspace = \"copy\"\n",
		},
		{
			"disk size unit",
			"[box]\ndisk = \"64G\"\n",
			"[box]\ndisk = \"64\"\n",
		},
		{
			"disk size minimum",
			"[box]\ndisk = \"64M\"\n",
			"[box]\ndisk = \"32M\"\n",
		},
		{
			"disk size maximum",
			"[box]\ndisk = \"16384G\"\n",
			"[box]\ndisk = \"16385G\"\n",
		},
		{
			"port range",
			"[box]\nports = [65535]\n",
			"[box]\nports = [65536]\n",
		},
		{
			"sudo is a boolean",
			"[box]\nsudo = false\n",
			"[box]\nsudo = \"yes\"\n",
		},
		{
			"shadow stays in the project",
			"[box]\nshadow = [\".venv\"]\n",
			"[box]\nshadow = [\"../elsewhere\"]\n",
		},
		{
			"shadow is relative",
			"[box]\nshadow = [\"target/debug\"]\n",
			"[box]\nshadow = [\"/tmp/target\"]\n",
		},
		{
			"shadow leaves .git alone",
			"[box]\nshadow = [\".gitlab\"]\n",
			"[box]\nshadow = [\".git/hooks\"]\n",
		},
		{
			"shadow path is clean",
			"[box]\nshadow = [\"a/b\"]\n",
			"[box]\nshadow = [\"./.git\"]\n",
		},
		{
			"shadow path is not the project",
			"[box]\nshadow = [\"a\"]\n",
			"[box]\nshadow = [\".\"]\n",
		},
		{
			"shadow directories are distinct",
			"[box]\nshadow = [\"a/b\", \"a/c\"]\n",
			"[box]\nshadow = [\"a/b\", \"a_b\"]\n",
		},
		{
			"setup commands are single lines",
			"[setup]\ncommands = [\"npm ci\"]\n",
			"[setup]\ncommands = [\"npm ci\\nnpm test\"]\n",
		},
		{
			"setup commands say something",
			"[setup]\ncommands = [\"make\"]\n",
			"[setup]\ncommands = [\"  \"]\n",
		},
		{
			"checkpoint patterns are relative",
			"[checkpoint]\nignore = [\"data/*.log\"]\n",
			"[checkpoint]\nignore = [\"../data\"]\n",
		},
		{
			"checkpoint auto and gitignore are booleans",
			"[checkpoint]\nauto = false\ngitignore = true\n",
			"[checkpoint]\nauto = \"no\"\n",
		},
		{
			"checkpoint max_auto range",
			"[checkpoint]\nmax_auto = 0\n",
			"[checkpoint]\nmax_auto = -1\n",
		},
		{
			"egress hosts are host patterns",
			"[egress]\nhosts = [\"example.com:*\"]\n",
			"[egress]\nhosts = [\"https://example.com/path\"]\n",
		},
		{
			"secret names",
			"[secrets]\nrequire = [\"stripe\"]\n",
			"[secrets]\nrequire = [\"Stripe\"]\n",
		},
		{
			"the broker's own secret name",
			"[secrets]\nrequire = [\"prison-key\"]\n",
			"[secrets]\nrequire = [\"prison\"]\n",
		},
		{
			"environment names",
			"[environment]\n_RAILS_ENV2 = \"development\"\n",
			"[environment]\n2RAILS = \"development\"\n",
		},
		{
			"environment names prison owns",
			"[environment]\nPRISONER = \"1\"\n",
			"[environment]\nPRISON_ROOT = \"/tmp\"\n",
		},
		{
			"environment names confinement owns",
			"[environment]\nSSL_CERT_DIR = \"/etc\"\n",
			"[environment]\nSSL_CERT_FILE = \"/tmp/ca.pem\"\n",
		},
		{
			"environment values",
			"[environment]\nPORT = 3000\n",
			"[environment]\nPORT = [3000, 3001]\n",
		},
		{
			"values are single lines",
			"[environment]\nGREETING = \"hello there\"\n",
			"[environment]\nGREETING = \"hello\\nthere\"\n",
		},
		{
			"setup commands reject ANSI escapes",
			"[setup]\ncommands = [\"make build\"]\n",
			"[setup]\ncommands = [\"echo \\u001b[31mred\"]\n",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.rule, func(t *testing.T) {
			accepted := writeConfigFile(t, "prison.toml", testCase.accept)
			if _, err := loadProjectFile(t, accepted); err != nil {
				t.Errorf("LoadProject(%q) error = %v, want nil", testCase.accept, err)
			}
			refused := writeConfigFile(t, "prison.toml", testCase.reject)
			project, err := loadProjectFile(t, refused)
			requireUnusableShape(t, refused, err)
			if project != nil {
				t.Errorf("LoadProject = %+v, want nil", project)
			}
		})
	}
}

func TestLoadProjectEmptyListsAreDeclared(t *testing.T) {
	path := writeConfigFile(t, "prison.toml",
		"[prison]\ninmates = []\n\n[box]\nports = []\n")
	project, err := loadProjectFile(t, path)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if project.Prison.Inmates == nil || len(*project.Prison.Inmates) != 0 {
		t.Errorf("inmates = %v, want a declared empty list",
			project.Prison.Inmates)
	}
	if project.Box.Ports == nil || len(*project.Box.Ports) != 0 {
		t.Errorf("ports = %v, want a declared empty list", project.Box.Ports)
	}
}

func TestLoadProjectUnknownKeyNamesWhatIsAccepted(t *testing.T) {
	path := writeConfigFile(t, "prison.toml", "[box]\ncpu = 4\n")
	_, err := loadProjectFile(t, path)
	if err == nil {
		t.Fatalf("LoadProject error = nil, want an error")
	}
	message := err.Error()
	wanted := []string{`"cpu"`, "[box]", "cpus, disk, memory, ports, shadow, sudo, workspace"}
	for _, want := range wanted {
		if !strings.Contains(message, want) {
			t.Errorf("error = %q, want it to contain %q", message, want)
		}
	}
}

func TestLoadProjectUnknownTableNamesWhatIsAccepted(t *testing.T) {
	path := writeConfigFile(t, "prison.toml", "[image]\nname = \"debian\"\n")
	_, err := loadProjectFile(t, path)
	if err == nil {
		t.Fatalf("LoadProject error = nil, want an error")
	}
	want := "box, checkpoint, egress, environment, inmates, mcp, prison, secrets, setup"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to contain %q", err, want)
	}
}
