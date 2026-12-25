package plugin

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestRunHostOperationsSetsAndReplaces(t *testing.T) {
	home := t.TempDir()
	persisted := t.TempDir()
	write(t, filepath.Join(persisted, "state.json"), `{"ui": "plain", "keep": 1}`)
	inmate := &Inmate{Name: "setter", Manifest: Manifest{Host: HostTable{
		JSON: []HostJSONOperation{{
			To:  "state.json",
			Set: map[string]string{"ui.theme": "dark", "id": "${project_id}"},
		}},
	}}}

	_, notes, err := RunHostOperations(inmate, home, persisted,
		Placeholders{ProjectID: "0123456789ab"})
	if err != nil {
		t.Fatalf("RunHostOperations: %v", err)
	}
	state := readJSON(t, filepath.Join(persisted, "state.json"))
	if state["id"] != "0123456789ab" {
		t.Errorf("id = %v, want 0123456789ab", state["id"])
	}
	ui, ok := state["ui"].(map[string]any)
	if !ok || ui["theme"] != "dark" {
		t.Errorf("ui = %v, want {theme: dark}", state["ui"])
	}
	if state["keep"] == nil {
		t.Errorf("state = %v, want keep", state)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "was not an object") {
		t.Errorf("notes = %v, want one \"was not an object\" note", notes)
	}
}

func TestRunHostOperationsWhenCredentialAndRemove(t *testing.T) {
	home := t.TempDir()
	persisted := t.TempDir()
	inmate := &Inmate{Name: "example", Manifest: Manifest{Host: HostTable{
		JSON: []HostJSONOperation{
			{
				To:             "example/settings.json",
				WhenCredential: []string{"EXAMPLE_API_KEY"},
				Set:            map[string]string{"authMode": "api-key"},
			},
			{
				To:             "example/settings.json",
				WhenCredential: []string{"EXAMPLE_OAUTH_REFRESH_TOKEN"},
				Remove:         []string{"authMode"},
			},
			{
				To:             "placeholder-oauth.json",
				WhenCredential: []string{"EXAMPLE_OAUTH_REFRESH_TOKEN"},
				Set: map[string]string{
					"type":          "authorized_user",
					"refresh_token": "prison-placeholder-${project_id}",
				},
			},
		},
	}}}

	_, _, err := RunHostOperations(inmate, home, persisted, Placeholders{
		ProjectID:        "aabbccddeeff",
		ActiveCredential: "EXAMPLE_API_KEY",
	})
	if err != nil {
		t.Fatalf("API key run: %v", err)
	}
	settings := readJSON(t, filepath.Join(persisted, "example", "settings.json"))
	if settings["authMode"] != "api-key" {
		t.Fatalf("authMode = %v, want api-key", settings["authMode"])
	}
	if _, err := os.Stat(
		filepath.Join(persisted, "placeholder-oauth.json")); !os.IsNotExist(err) {
		t.Fatalf("placeholder-oauth.json exists in API key mode")
	}

	_, _, err = RunHostOperations(inmate, home, persisted, Placeholders{
		ProjectID:        "aabbccddeeff",
		ActiveCredential: "EXAMPLE_OAUTH_REFRESH_TOKEN",
	})
	if err != nil {
		t.Fatalf("OAuth run: %v", err)
	}
	settings = readJSON(t, filepath.Join(persisted, "example", "settings.json"))
	if _, present := settings["authMode"]; present {
		t.Fatalf("authMode survived OAuth mode: %v", settings)
	}
	oauthFile := readJSON(t, filepath.Join(persisted, "placeholder-oauth.json"))
	if oauthFile["type"] != "authorized_user" ||
		oauthFile["refresh_token"] != "prison-placeholder-aabbccddeeff" {
		t.Fatalf("placeholder-oauth.json = %v", oauthFile)
	}
}

func TestRunHostOperationsWhenAuth(t *testing.T) {
	home := t.TempDir()
	persisted := t.TempDir()
	inmate := &Inmate{Name: "example", Manifest: Manifest{Host: HostTable{
		JSON: []HostJSONOperation{
			{
				To:       "example/settings.json",
				WhenAuth: AuthModeBroker,
				Set:      map[string]string{"modelProvider": "gemini"},
			},
			{
				To:       "example/settings.json",
				WhenAuth: AuthModeInBox,
				Remove:   []string{"modelProvider"},
			},
		},
	}}}

	if _, _, err := RunHostOperations(inmate, home, persisted, Placeholders{
		ProjectID: "aabbccddeeff",
	}); err != nil {
		t.Fatalf("broker run: %v", err)
	}
	settings := readJSON(t, filepath.Join(persisted, "example", "settings.json"))
	if settings["modelProvider"] != "gemini" {
		t.Fatalf("modelProvider = %v, want gemini", settings["modelProvider"])
	}

	if _, _, err := RunHostOperations(inmate, home, persisted, Placeholders{
		ProjectID:  "aabbccddeeff",
		InBoxLogin: true,
	}); err != nil {
		t.Fatalf("in-box run: %v", err)
	}
	settings = readJSON(t, filepath.Join(persisted, "example", "settings.json"))
	if _, present := settings["modelProvider"]; present {
		t.Fatalf("modelProvider survived in-box login: %v", settings)
	}
}

func TestMirrorHostOperationsJSONFromDeletionWithSubsequentSet(t *testing.T) {
	home := t.TempDir()
	persisted := t.TempDir()
	inmate := &Inmate{Name: "example", Manifest: Manifest{Host: HostTable{
		Root: "~/.example",
		JSON: []HostJSONOperation{
			{
				From: "settings.json",
				To:   "settings.json",
				Keep: []string{"theme"},
			},
			{
				To:       "settings.json",
				WhenAuth: AuthModeBroker,
				Set:      map[string]string{"modelProvider": "gemini"},
			},
			{
				To:       "settings.json",
				WhenAuth: AuthModeInBox,
				Remove:   []string{"modelProvider"},
			},
		},
	}}}

	write(t, filepath.Join(home, ".example", "settings.json"), `{"theme": "dark"}`)
	if _, err := MirrorHostOperations(
		inmate, home, persisted, Placeholders{}); err != nil {
		t.Fatalf("initial mirror: %v", err)
	}
	settings := readJSON(t, filepath.Join(persisted, "settings.json"))
	if settings["theme"] != "dark" || settings["modelProvider"] != "gemini" {
		t.Fatalf("initial settings = %v", settings)
	}

	if err := os.Remove(
		filepath.Join(home, ".example", "settings.json")); err != nil {
		t.Fatal(err)
	}
	res, err := MirrorHostOperations(inmate, home, persisted, Placeholders{})
	if err != nil {
		t.Fatalf("broker mirror after delete: %v", err)
	}
	settings = readJSON(t, filepath.Join(persisted, "settings.json"))
	if _, present := settings["theme"]; present {
		t.Fatalf("theme survived host deletion: %v", settings)
	}
	if settings["modelProvider"] != "gemini" {
		t.Fatalf("modelProvider = %v, want gemini", settings["modelProvider"])
	}
	if slices.Contains(res.Removed, "settings.json") {
		t.Fatalf("Removed = %v, want recreated settings.json omitted", res.Removed)
	}

	res, err = MirrorHostOperations(
		inmate, home, persisted, Placeholders{InBoxLogin: true})
	if err != nil {
		t.Fatalf("in-box mirror after delete: %v", err)
	}
	if _, err := os.Stat(
		filepath.Join(persisted, "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("settings.json still exists in in-box mode (err=%v)", err)
	}
	if !slices.Contains(res.Removed, "settings.json") {
		t.Fatalf("Removed = %v, want settings.json", res.Removed)
	}
}

func TestMirrorHostOperationsKeepsDestinationOnInvalidHostJSON(t *testing.T) {
	home := t.TempDir()
	persisted := t.TempDir()
	inmate := &Inmate{Name: "example", Manifest: Manifest{Host: HostTable{
		Root: "~/.example",
		JSON: []HostJSONOperation{{
			From: "settings.json",
			To:   "settings.json",
			Keep: []string{"theme"},
		}},
	}}}
	write(t, filepath.Join(persisted, "settings.json"), "{\"theme\": \"dark\"}\n")
	write(t, filepath.Join(home, ".example", "settings.json"), `{not valid json`)

	res, err := MirrorHostOperations(inmate, home, persisted, Placeholders{})
	if err != nil {
		t.Fatalf("MirrorHostOperations: %v", err)
	}
	settings := readJSON(t, filepath.Join(persisted, "settings.json"))
	if settings["theme"] != "dark" {
		t.Fatalf("settings = %v, want preserved", settings)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("Removed = %v, want none", res.Removed)
	}
	if len(res.Notes) != 1 || !strings.HasPrefix(res.Notes[0], "ignored ") ||
		strings.Count(res.Notes[0], "settings.json") != 1 {
		t.Fatalf("Notes = %v, want single-path ignored note", res.Notes)
	}
}

func TestHostJSONMergePreservesBoxOwnedKeys(t *testing.T) {
	home := t.TempDir()
	persisted := t.TempDir()
	inmate := claudeInmate(t)

	write(t, filepath.Join(persisted, "settings.json"), `{
  "model": "sonnet",
  "enabledPlugins": {"ponytail@repo": true},
  "extraKnownMarketplaces": {"repo": {"source": {"source": "github", "repo": "owner/repo"}}},
  "enabledMcpjsonServers": ["linear"]
}`)
	write(t, filepath.Join(home, ".claude", "settings.json"), `{
  "model": "opus",
  "theme": "dark",
  "hooks": {"Stop": "say done"}
}`)

	placeholders := Placeholders{
		PlaceholderTail: "tail", Inmate: "claude", ProjectID: "proj",
	}
	if _, _, err := RunHostOperations(
		inmate, home, persisted, placeholders); err != nil {
		t.Fatalf("RunHostOperations: %v", err)
	}
	settings := readJSON(t, filepath.Join(persisted, "settings.json"))
	if settings["model"] != "opus" || settings["theme"] != "dark" {
		t.Fatalf("host keep keys not merged: %v", settings)
	}
	if _, leaked := settings["hooks"]; leaked {
		t.Fatalf("hooks leaked from host: %v", settings)
	}
	for _, key := range []string{
		"enabledPlugins", "extraKnownMarketplaces", "enabledMcpjsonServers",
	} {
		if _, kept := settings[key]; !kept {
			t.Fatalf("%s was wiped on RunHostOperations: %v", key, settings)
		}
	}

	write(t, filepath.Join(home, ".claude", "settings.json"), `{"model": "opus"}`)
	if _, err := MirrorHostOperations(
		inmate, home, persisted, placeholders); err != nil {
		t.Fatalf("MirrorHostOperations update: %v", err)
	}
	settings = readJSON(t, filepath.Join(persisted, "settings.json"))
	if _, present := settings["theme"]; present {
		t.Fatalf("removed host keep key theme survived mirror: %v", settings)
	}
	if _, kept := settings["enabledPlugins"]; !kept {
		t.Fatalf("enabledPlugins was wiped on MirrorHostOperations: %v", settings)
	}

	if err := os.Remove(
		filepath.Join(home, ".claude", "settings.json")); err != nil {
		t.Fatal(err)
	}
	res, err := MirrorHostOperations(inmate, home, persisted, placeholders)
	if err != nil {
		t.Fatalf("MirrorHostOperations delete: %v", err)
	}
	if slices.Contains(res.Removed, "settings.json") {
		t.Fatalf("Removed = %v, want settings.json kept with box-owned keys",
			res.Removed)
	}
	settings = readJSON(t, filepath.Join(persisted, "settings.json"))
	if _, present := settings["model"]; present {
		t.Fatalf("model survived host settings.json deletion: %v", settings)
	}
	if _, kept := settings["enabledPlugins"]; !kept {
		t.Fatalf("enabledPlugins was lost when host settings.json was deleted: %v",
			settings)
	}
}

func TestRunAuthOperationsOnlyTouchesAuthPlumbing(t *testing.T) {
	persisted := t.TempDir()
	inmate := &Inmate{Name: "agy", Manifest: Manifest{Host: HostTable{
		Root: "~/.gemini",
		Copy: []string{"GEMINI.md"},
		JSON: []HostJSONOperation{
			{
				From: "antigravity-cli/settings.json",
				To:   "antigravity-cli/settings.json",
				Keep: []string{"colorScheme"},
			},
			{
				To:       "antigravity-cli/settings.json",
				WhenAuth: AuthModeBroker,
				Set:      map[string]string{"modelProvider": "gemini"},
			},
			{
				To:       "antigravity-cli/settings.json",
				WhenAuth: AuthModeInBox,
				Remove:   []string{"modelProvider"},
			},
		},
	}}}

	write(t, filepath.Join(persisted, "antigravity-cli", "settings.json"),
		`{"colorScheme": "box-only", "customKey": true}`)
	if err := RunAuthOperations(
		inmate, persisted, Placeholders{InBoxLogin: false}); err != nil {
		t.Fatalf("RunAuthOperations broker: %v", err)
	}
	settings := readJSON(t,
		filepath.Join(persisted, "antigravity-cli", "settings.json"))
	if settings["modelProvider"] != "gemini" ||
		settings["colorScheme"] != "box-only" ||
		settings["customKey"] != true {
		t.Fatalf("broker settings = %v", settings)
	}
	if _, err := os.Stat(
		filepath.Join(persisted, "GEMINI.md")); !os.IsNotExist(err) {
		t.Fatalf("RunAuthOperations unexpectedly created GEMINI.md")
	}

	if err := RunAuthOperations(
		inmate, persisted, Placeholders{InBoxLogin: true}); err != nil {
		t.Fatalf("RunAuthOperations in-box: %v", err)
	}
	settings = readJSON(t,
		filepath.Join(persisted, "antigravity-cli", "settings.json"))
	if _, present := settings["modelProvider"]; present {
		t.Fatalf("modelProvider was not removed in in-box mode: %v", settings)
	}
	if settings["colorScheme"] != "box-only" || settings["customKey"] != true {
		t.Fatalf("in-box settings clobbered box keys: %v", settings)
	}
}

func TestRunHostOperationsPreservesMalformedDestinationJSON(t *testing.T) {
	home := t.TempDir()
	persisted := t.TempDir()
	broken := "{not valid json\n"
	write(t, filepath.Join(persisted, "settings.json"), broken)
	write(t, filepath.Join(home, "settings.json"), `{"theme": "dark"}`)

	t.Run("patch in place", func(t *testing.T) {
		inmate := &Inmate{Name: "demo", Manifest: Manifest{Host: HostTable{
			JSON: []HostJSONOperation{{
				To:  "settings.json",
				Set: map[string]string{"model": "sonnet"},
			}},
		}}}
		if _, _, err := RunHostOperations(
			inmate, home, persisted, Placeholders{}); err == nil {
			t.Fatal("RunHostOperations = nil, want error for malformed destination JSON")
		}
		got, err := os.ReadFile(filepath.Join(persisted, "settings.json"))
		if err != nil || string(got) != broken {
			t.Fatalf("settings.json = %q, %v, want untouched %q", got, err, broken)
		}
	})

	t.Run("merge from host", func(t *testing.T) {
		inmate := &Inmate{Name: "demo", Manifest: Manifest{Host: HostTable{
			JSON: []HostJSONOperation{{
				From: "settings.json",
				To:   "settings.json",
				Keep: []string{"theme"},
			}},
		}}}
		if _, _, err := RunHostOperations(
			inmate, home, persisted, Placeholders{}); err == nil {
			t.Fatal("RunHostOperations = nil, want error for malformed destination JSON")
		}
		got, err := os.ReadFile(filepath.Join(persisted, "settings.json"))
		if err != nil || string(got) != broken {
			t.Fatalf("settings.json = %q, %v, want untouched %q", got, err, broken)
		}
	})
}

func TestRunHostOperationsRejectsNonRegularPersistedJSON(t *testing.T) {
	home := t.TempDir()
	persisted := t.TempDir()
	fifoPath := filepath.Join(persisted, "settings.json")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	inmate := &Inmate{Name: "demo", Manifest: Manifest{Host: HostTable{
		JSON: []HostJSONOperation{{
			To:  "settings.json",
			Set: map[string]string{"model": "sonnet"},
		}},
	}}}
	_, _, err := RunHostOperations(inmate, home, persisted, Placeholders{})
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("RunHostOperations(FIFO) = %v, want not a regular file", err)
	}
}
