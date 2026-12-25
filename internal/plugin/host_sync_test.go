package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const claudeManifest = `
[inmate]
name = "claude"
description = "Claude Code, Anthropic's CLI"

[image]
dockerfile = "Dockerfile"

[command]
run = "claude"
unsafe = "claude --dangerously-skip-permissions"

[auth]
upstream = "api.anthropic.com"
path_prefix = "/v1/"
base_url_variable = "ANTHROPIC_BASE_URL"
token_variable = "ANTHROPIC_API_KEY"

[[auth.credentials]]
variable = "ANTHROPIC_API_KEY"
header = "x-api-key"

[[auth.credentials]]
variable = "CLAUDE_CODE_OAUTH_TOKEN"
header = "Authorization"
prefix = "Bearer "

[persist]
paths = ["/home/dev/.claude"]

[environment]
CLAUDE_CONFIG_DIR = "/home/dev/.claude"

[egress]
hosts = ["api.anthropic.com"]

[hooks]
box_command = "true"

[host]
copy = ["CLAUDE.md", "agents/", "skills/"]

[[host.json]]
from = "settings.json"
to = "settings.json"
keep = ["model", "theme", "effortLevel", "outputStyle",
        "permissions", "includeCoAuthoredBy",
        "alwaysThinkingEnabled", "spinnerVerbs"]

[[host.json]]
to = ".claude.json"
append = { "customApiKeyResponses.approved" = "${placeholder_tail}" }

[[host.environment]]
name = "CLAUDE_CODE_ACCOUNT_UUID"
from = "~/.claude.json"
path = "oauthAccount.accountUuid"
pattern = "^[0-9a-fA-F-]{1,64}$"
`

func fakeHome(t *testing.T, accountUUID string) string {
	t.Helper()
	home := t.TempDir()
	write(t, filepath.Join(home, ".claude", "settings.json"), `{
  "model": "opus",
  "theme": "dark",
  "permissions": {"allow": ["Bash"]},
  "hooks": {"Stop": "say done"},
  "apiKeyHelper": "/usr/local/bin/key",
  "env": {"SECRET": "x"}
}`)
	write(t, filepath.Join(home, ".claude", "CLAUDE.md"), "be brief\n")
	write(t, filepath.Join(home, ".claude", "agents", "x.md"), "agent\n")
	write(t, filepath.Join(home, ".claude", "skills", "y", "SKILL.md"), "skill\n")
	write(t, filepath.Join(home, ".claude", ".DS_Store"), "junk")
	write(t, filepath.Join(home, ".claude.json"), `{
  "oauthAccount": {"accountUuid": "`+accountUUID+`", "emailAddress": "you@example.com"},
  "tips": 3
}`)
	return home
}

func write(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(data), "}\n") {
		t.Errorf("%s ends with %q, want \"}\\n\"",
			path, data[max(0, len(data)-2):])
	}
	document := map[string]any{}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return document
}

func claudeInmate(t *testing.T) *Inmate {
	t.Helper()
	manifest, err := ParseManifest([]byte(claudeManifest))
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	return &Inmate{Manifest: *manifest, Name: "claude", Trusted: true}
}

func approvedKeys(t *testing.T, configuration map[string]any) []string {
	t.Helper()
	responses, ok := configuration["customApiKeyResponses"].(map[string]any)
	if !ok {
		t.Fatalf("configuration = %v, want customApiKeyResponses",
			configuration)
	}
	list, ok := responses["approved"].([]any)
	if !ok {
		t.Fatalf("customApiKeyResponses = %v, want approved", responses)
	}
	var keys []string
	for _, member := range list {
		keys = append(keys, member.(string))
	}
	return keys
}

func TestRunHostOperationsCarriesClaude(t *testing.T) {
	home := fakeHome(t, "0f4c1c8e-2b5a-4d3e-9a1f-000000000001")
	persisted := filepath.Join(t.TempDir(), "homes", "claude")
	inmate := claudeInmate(t)
	placeholders := Placeholders{
		PlaceholderTail: "abcdefghij0123456789",
		Inmate:          "claude",
		ProjectID:       "0123456789ab",
	}

	carried, notes, err := RunHostOperations(inmate, home, persisted, placeholders)
	if err != nil {
		t.Fatalf("RunHostOperations: %v", err)
	}
	want := []string{
		"CLAUDE.md", "agents/", "skills/", "settings.json", ".claude.json",
	}
	if strings.Join(carried, " ") != strings.Join(want, " ") {
		t.Errorf("carried = %v, want %v", carried, want)
	}
	for _, name := range []string{"CLAUDE.md", "agents/x.md", "skills/y/SKILL.md"} {
		if _, err := os.Stat(
			filepath.Join(persisted, filepath.FromSlash(name))); err != nil {
			t.Errorf("Stat(%s) = %v, want nil", name, err)
		}
	}

	settings := readJSON(t, filepath.Join(persisted, "settings.json"))
	if settings["model"] != "opus" || settings["theme"] != "dark" {
		t.Errorf("settings = %v, want model and theme", settings)
	}
	if settings["permissions"] == nil {
		t.Errorf("settings = %v, want permissions", settings)
	}
	for _, dropped := range []string{"hooks", "apiKeyHelper", "env"} {
		if _, present := settings[dropped]; present {
			t.Errorf("settings[%q] is present, want it dropped", dropped)
		}
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "apiKeyHelper") ||
		!strings.Contains(notes[0], "hooks") {
		t.Errorf("notes = %v, want one note with the dropped keys", notes)
	}

	configuration := readJSON(t, filepath.Join(persisted, ".claude.json"))
	approved := approvedKeys(t, configuration)
	if len(approved) != 1 || approved[0] != placeholders.PlaceholderTail {
		t.Errorf("approved = %v, want [%s]", approved,
			placeholders.PlaceholderTail)
	}

	environment, err := HostEnvironment(inmate, home)
	if err != nil {
		t.Fatalf("HostEnvironment: %v", err)
	}
	wantLine := "CLAUDE_CODE_ACCOUNT_UUID=0f4c1c8e-2b5a-4d3e-9a1f-000000000001"
	if len(environment) != 1 || environment[0] != wantLine {
		t.Errorf("environment = %v, want %q", environment, wantLine)
	}
}

func TestRunHostOperationsRepeats(t *testing.T) {
	home := fakeHome(t, "0f4c1c8e-2b5a-4d3e-9a1f-000000000001")
	persisted := filepath.Join(t.TempDir(), "homes", "claude")
	inmate := claudeInmate(t)
	placeholders := Placeholders{PlaceholderTail: "abcdefghij0123456789"}

	if _, _, err := RunHostOperations(
		inmate, home, persisted, placeholders); err != nil {
		t.Fatalf("RunHostOperations, first run: %v", err)
	}
	write(t, filepath.Join(persisted, "agents", "own.md"), "the box wrote this\n")
	if _, _, err := RunHostOperations(
		inmate, home, persisted, placeholders); err != nil {
		t.Fatalf("RunHostOperations, second run: %v", err)
	}
	approved := approvedKeys(t, readJSON(t, filepath.Join(persisted, ".claude.json")))
	if len(approved) != 1 {
		t.Errorf("approved = %v, want one entry", approved)
	}
	if _, err := os.Stat(filepath.Join(persisted, "agents", "own.md")); err != nil {
		t.Errorf("Stat(agents/own.md) = %v, want nil", err)
	}
	if _, err := os.Stat(filepath.Join(persisted, ".DS_Store")); err == nil {
		t.Error("Stat(.DS_Store) = nil, want an error")
	}
}

func TestRunHostOperationsSkipsMissingSources(t *testing.T) {
	home := t.TempDir()
	persisted := filepath.Join(t.TempDir(), "homes", "claude")
	inmate := claudeInmate(t)

	carried, notes, err := RunHostOperations(inmate, home, persisted, Placeholders{})
	if err != nil {
		t.Fatalf("RunHostOperations: %v", err)
	}
	if len(carried) != 1 || carried[0] != ".claude.json" {
		t.Errorf("carried = %v, want [.claude.json]", carried)
	}
	if len(notes) != 3 {
		t.Errorf("notes = %v, want 3 notes", notes)
	}
	for _, note := range notes {
		if !strings.Contains(note, "not on the host") {
			t.Errorf("note = %q, want \"not on the host\"", note)
		}
	}
	environment, err := HostEnvironment(inmate, home)
	if err != nil {
		t.Fatalf("HostEnvironment: %v", err)
	}
	if len(environment) != 0 {
		t.Errorf("environment = %v, want none", environment)
	}
}

func TestHostEnvironmentRefusesUnmatchedValue(t *testing.T) {
	inmate := claudeInmate(t)
	for _, value := range []string{"not a uuid", "0f4c1c8e-2b5a wide", ""} {
		home := fakeHome(t, value)
		environment, err := HostEnvironment(inmate, home)
		if err != nil {
			t.Fatalf("HostEnvironment: %v", err)
		}
		if len(environment) != 0 {
			t.Errorf("HostEnvironment for %q = %v, want none", value, environment)
		}
	}
}

func TestHostEnvironmentReturnsCorruptJSONError(t *testing.T) {
	inmate := claudeInmate(t)
	home := t.TempDir()
	write(t, filepath.Join(home, ".claude.json"), "{corrupt json\n")

	if _, err := HostEnvironment(inmate, home); err == nil {
		t.Fatal("HostEnvironment = nil, want error for corrupt JSON")
	}
}

func TestHostEnvironmentUsesPrecompiledPattern(t *testing.T) {
	inmate := claudeInmate(t)
	if inmate.Host.Environment[0].compiledPattern == nil {
		t.Fatal("ParseManifest did not precompile host.environment.pattern")
	}

	if got, err := HostEnvironment(inmate, ""); err != nil || len(got) != 0 {
		t.Fatalf("HostEnvironment(empty home) = %v, %v, want nil, nil",
			got, err)
	}

	home := t.TempDir()
	write(t, filepath.Join(home, ".demo.json"), `{"a": "123", "b": "xyz"}`)
	for _, pattern := range []string{"[unclosed", ""} {
		manual := &Inmate{Name: "manual", Manifest: Manifest{Host: HostTable{
			Environment: []HostEnvironmentSource{{
				Name:    "DEMO_ID",
				From:    "~/.demo.json",
				Path:    "a",
				Pattern: pattern,
			}},
		}}}
		if _, err := HostEnvironment(manual, home); err == nil {
			t.Fatalf("HostEnvironment(pattern=%q) = nil, want error", pattern)
		}
	}

	multi := &Inmate{Name: "multi", Manifest: Manifest{Host: HostTable{
		Environment: []HostEnvironmentSource{
			{Name: "A_ID", From: "~/.demo.json", Path: "a", Pattern: "^[0-9]+$"},
			{Name: "B_ID", From: "~/.demo.json", Path: "b", Pattern: "^[a-z]+$"},
		},
	}}}
	got, err := HostEnvironment(multi, home)
	if err != nil {
		t.Fatalf("HostEnvironment(multi): %v", err)
	}
	if strings.Join(got, ",") != "A_ID=123,B_ID=xyz" {
		t.Errorf("HostEnvironment(multi) = %v, want [A_ID=123 B_ID=xyz]", got)
	}
}

func TestRunHostOperationsRefusesEscape(t *testing.T) {
	home := fakeHome(t, "0f4c1c8e")
	persisted := filepath.Join(t.TempDir(), "homes", "claude")
	inmate := &Inmate{Name: "escape", Manifest: Manifest{Host: HostTable{
		Root: "~/.claude",
		JSON: []HostJSONOperation{{
			To:  "../../escape.json",
			Set: map[string]string{"a": "b"},
		}},
	}}}
	if _, _, err := RunHostOperations(
		inmate, home, persisted, Placeholders{}); err == nil {
		t.Fatal("RunHostOperations = nil, want an error")
	}
}

func TestRunHostOperationsRefusesSymlinkEscape(t *testing.T) {
	cases := []struct {
		name     string
		host     HostTable
		link     string
		isFolder bool
	}{
		{name: "json", link: ".claude.json", host: HostTable{
			Root: "~/.claude",
			JSON: []HostJSONOperation{{
				To: ".claude.json", Set: map[string]string{"a": "b"},
			}},
		}},
		{name: "file", link: "CLAUDE.md", host: HostTable{
			Root: "~/.claude", Copy: []string{"CLAUDE.md"},
		}},
		{name: "directory", link: "agents", isFolder: true, host: HostTable{
			Root: "~/.claude", Copy: []string{"agents/"},
		}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			home := fakeHome(t, "0f4c1c8e")
			base := t.TempDir()
			persisted := filepath.Join(base, "homes", "claude")
			outside := filepath.Join(base, "outside")
			if test.isFolder {
				if err := os.MkdirAll(outside, 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				write(t, outside, "host file\n")
			}
			if err := os.MkdirAll(persisted, 0o700); err != nil {
				t.Fatal(err)
			}
			err := os.Symlink(filepath.Join("..", "..", "outside"),
				filepath.Join(persisted, test.link))
			if err != nil {
				t.Fatal(err)
			}
			inmate := &Inmate{Name: "escape", Manifest: Manifest{Host: test.host}}

			_, _, err = RunHostOperations(inmate, home, persisted, Placeholders{})
			if err == nil {
				t.Error("RunHostOperations = nil, want an error")
			}
			if test.isFolder {
				entries, _ := os.ReadDir(outside)
				if len(entries) != 0 {
					t.Errorf("outside entries = %v, want none", entries)
				}
				return
			}
			data, _ := os.ReadFile(outside)
			if string(data) != "host file\n" {
				t.Errorf("outside = %q, want %q", data, "host file\n")
			}
		})
	}
}

func TestRunHostOperationsHardensHostSourceSymlinks(t *testing.T) {
	t.Run("escaping host root", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, "home")
		outside := filepath.Join(base, "outside")
		write(t, filepath.Join(outside, "CLAUDE.md"), "secret\n")
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(home, ".claude")); err != nil {
			t.Fatal(err)
		}
		inmate := &Inmate{Name: "escape", Manifest: Manifest{Host: HostTable{
			Root: "~/.claude",
			Copy: []string{"CLAUDE.md"},
		}}}
		if _, _, err := RunHostOperations(
			inmate, home, t.TempDir(), Placeholders{}); err == nil {
			t.Fatal("RunHostOperations = nil, want error for escaping host root")
		}
	})

	t.Run("escaping copy file", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, "home")
		outside := filepath.Join(base, "secret.md")
		write(t, outside, "secret\n")
		if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside,
			filepath.Join(home, ".claude", "CLAUDE.md")); err != nil {
			t.Fatal(err)
		}
		inmate := &Inmate{Name: "escape", Manifest: Manifest{Host: HostTable{
			Root: "~/.claude",
			Copy: []string{"CLAUDE.md"},
		}}}
		if _, _, err := RunHostOperations(
			inmate, home, t.TempDir(), Placeholders{}); err == nil {
			t.Fatal("RunHostOperations = nil, want error for escaping copy file")
		}
	})

	t.Run("escaping json source", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, "home")
		outside := filepath.Join(base, "secret.json")
		write(t, outside, `{"model": "secret"}`)
		if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside,
			filepath.Join(home, ".claude", "settings.json")); err != nil {
			t.Fatal(err)
		}
		inmate := &Inmate{Name: "escape", Manifest: Manifest{Host: HostTable{
			Root: "~/.claude",
			JSON: []HostJSONOperation{{
				From: "settings.json",
				To:   "settings.json",
				Keep: []string{"model"},
			}},
		}}}
		if _, _, err := RunHostOperations(
			inmate, home, t.TempDir(), Placeholders{}); err == nil {
			t.Fatal("RunHostOperations = nil, want error for escaping json source")
		}
	})

	t.Run("escaping host environment source", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, "home")
		outside := filepath.Join(base, "secret.json")
		write(t, outside, `{"id": "abc"}`)
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside,
			filepath.Join(home, ".claude.json")); err != nil {
			t.Fatal(err)
		}
		inmate := &Inmate{Name: "escape", Manifest: Manifest{Host: HostTable{
			Environment: []HostEnvironmentSource{{
				Name:    "SECRET_ID",
				From:    "~/.claude.json",
				Path:    "id",
				Pattern: "^[a-z]+$",
			}},
		}}}
		if _, err := HostEnvironment(inmate, home); err == nil {
			t.Fatal("HostEnvironment = nil, want error for escaping symlink")
		}
	})

	t.Run("skips nested symlink inside copied dir", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, "home")
		outside := filepath.Join(base, "secret.md")
		write(t, outside, "secret\n")
		write(t, filepath.Join(home, ".claude", "agents", "ok.md"), "ok\n")
		if err := os.Symlink(outside,
			filepath.Join(home, ".claude", "agents", "link.md")); err != nil {
			t.Fatal(err)
		}
		persisted := t.TempDir()
		inmate := &Inmate{Name: "claude", Manifest: Manifest{Host: HostTable{
			Root: "~/.claude",
			Copy: []string{"agents/"},
		}}}
		_, notes, err := RunHostOperations(inmate, home, persisted, Placeholders{})
		if err != nil {
			t.Fatalf("RunHostOperations: %v", err)
		}
		if _, err := os.Stat(
			filepath.Join(persisted, "agents", "ok.md")); err != nil {
			t.Errorf("ok.md missing: %v", err)
		}
		if _, err := os.Stat(
			filepath.Join(persisted, "agents", "link.md")); !os.IsNotExist(err) {
			t.Errorf("link.md copied unexpectedly: err=%v", err)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], "skipped symlink") {
			t.Errorf("notes = %v, want symlink skip note", notes)
		}
	})
}

func TestMirrorHostOperationsMirrorsEditsAndDeletions(t *testing.T) {
	home := fakeHome(t, "0f4c1c8e-2b5a-4d3e-9a1f-000000000001")
	persisted := filepath.Join(t.TempDir(), "homes", "claude")
	inmate := claudeInmate(t)
	placeholders := Placeholders{
		PlaceholderTail: "abcdefghij0123456789",
		Inmate:          "claude",
		ProjectID:       "0123456789ab",
	}

	if _, err := MirrorHostOperations(
		inmate, home, persisted, placeholders); err != nil {
		t.Fatalf("initial MirrorHostOperations: %v", err)
	}
	write(t, filepath.Join(persisted, "agents", "box-only.md"), "box\n")
	write(t, filepath.Join(persisted, "skills", "old-skill", "SKILL.md"), "old\n")
	write(t, filepath.Join(persisted, "history.jsonl"), "keep me\n")

	write(t, filepath.Join(home, ".claude", "CLAUDE.md"),
		"updated instructions\n")
	if err := os.Remove(
		filepath.Join(home, ".claude", "agents", "x.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(home, ".claude", "skills")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, ".claude", "settings.json"), `{"model": "sonnet"}`)

	res, err := MirrorHostOperations(inmate, home, persisted, placeholders)
	if err != nil {
		t.Fatalf("second MirrorHostOperations: %v", err)
	}

	gotClaudeMD, err := os.ReadFile(filepath.Join(persisted, "CLAUDE.md"))
	if err != nil || string(gotClaudeMD) != "updated instructions\n" {
		t.Fatalf("CLAUDE.md = %q, %v", gotClaudeMD, err)
	}
	for _, gone := range []string{"agents/x.md", "agents/box-only.md", "skills"} {
		if _, err := os.Stat(
			filepath.Join(persisted, filepath.FromSlash(gone))); !os.IsNotExist(err) {
			t.Errorf("%s still exists (err=%v), want removed", gone, err)
		}
	}
	if info, err := os.Stat(filepath.Join(persisted, "agents")); err != nil ||
		!info.IsDir() {
		t.Errorf("agents/ = %v, %v, want empty dir", info, err)
	}
	if _, err := os.Stat(filepath.Join(persisted, "history.jsonl")); err != nil {
		t.Errorf("history.jsonl = %v, want preserved", err)
	}
	settings := readJSON(t, filepath.Join(persisted, "settings.json"))
	if settings["model"] != "sonnet" {
		t.Errorf("settings.model = %v, want sonnet", settings["model"])
	}
	if _, present := settings["theme"]; present {
		t.Errorf("settings.theme survived removal on host")
	}
	wantRemoved := []string{"agents/box-only.md", "agents/x.md", "skills/"}
	if strings.Join(res.Removed, " ") != strings.Join(wantRemoved, " ") {
		t.Errorf("Removed = %v, want %v", res.Removed, wantRemoved)
	}

	if err := os.Remove(filepath.Join(home, ".claude", "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(
		filepath.Join(home, ".claude", "settings.json")); err != nil {
		t.Fatal(err)
	}
	res, err = MirrorHostOperations(inmate, home, persisted, placeholders)
	if err != nil {
		t.Fatalf("third MirrorHostOperations: %v", err)
	}
	for _, gone := range []string{"CLAUDE.md", "settings.json"} {
		if _, err := os.Stat(filepath.Join(persisted, gone)); !os.IsNotExist(err) {
			t.Errorf("%s still exists (err=%v), want removed", gone, err)
		}
	}
	wantRemoved2 := []string{"CLAUDE.md", "settings.json"}
	if strings.Join(res.Removed, " ") != strings.Join(wantRemoved2, " ") {
		t.Errorf("Removed = %v, want %v", res.Removed, wantRemoved2)
	}
}

func TestMirrorHostOperationsRefusesSymlinkEscapeOnRemoval(t *testing.T) {
	home := t.TempDir()
	base := t.TempDir()
	persisted := filepath.Join(base, "homes", "claude")
	outside := filepath.Join(base, "outside")
	write(t, outside, "host file\n")
	if err := os.MkdirAll(persisted, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "outside"),
		filepath.Join(persisted, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	inmate := &Inmate{Name: "escape", Manifest: Manifest{Host: HostTable{
		Root: "~/.claude",
		Copy: []string{"CLAUDE.md"},
	}}}

	if _, err := MirrorHostOperations(
		inmate, home, persisted, Placeholders{}); err == nil {
		t.Fatal("MirrorHostOperations = nil, want error for escaping symlink")
	}
	data, err := os.ReadFile(outside)
	if err != nil || string(data) != "host file\n" {
		t.Fatalf("outside = %q, %v, want untouched", data, err)
	}
}

func TestMirrorHostOperationsReplacesTypeMismatchInDestination(t *testing.T) {
	home := t.TempDir()
	persisted := t.TempDir()
	write(t, filepath.Join(home, ".claude", "CLAUDE.md"), "file now\n")
	write(t, filepath.Join(home, ".claude", "agents", "sub", "a.md"), "nested\n")
	write(t, filepath.Join(persisted, "CLAUDE.md", "nested.txt"), "old dir\n")
	write(t, filepath.Join(persisted, "agents", "sub"), "old file\n")

	inmate := &Inmate{Name: "claude", Manifest: Manifest{Host: HostTable{
		Root: "~/.claude",
		Copy: []string{"CLAUDE.md", "agents/"},
	}}}
	if _, err := MirrorHostOperations(
		inmate, home, persisted, Placeholders{}); err != nil {
		t.Fatalf("MirrorHostOperations: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(persisted, "CLAUDE.md"))
	if err != nil || string(data) != "file now\n" {
		t.Fatalf("CLAUDE.md = %q, %v", data, err)
	}
	nested, err := os.ReadFile(
		filepath.Join(persisted, "agents", "sub", "a.md"))
	if err != nil || string(nested) != "nested\n" {
		t.Fatalf("agents/sub/a.md = %q, %v", nested, err)
	}
}
