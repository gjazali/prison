package plugin

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestApplyDefaultsCopiesFilesAndDeepMergesJSON(t *testing.T) {
	defaults := t.TempDir()
	persisted := t.TempDir()

	// Existing box state (e.g. from host seed + in-box plugin install).
	write(t, filepath.Join(persisted, "settings.json"), `{
  "model": "sonnet",
  "theme": "light",
  "permissions": {"allow": ["Read"], "defaultMode": "plan"},
  "enabledPlugins": {"ponytail@repo": true}
}`)
	write(t, filepath.Join(persisted, "CLAUDE.md"), "from host\n")

	// Prison-owned global defaults overlay.
	write(t, filepath.Join(defaults, "settings.json"), `{
  "theme": "dark",
  "permissions": {"defaultMode": "acceptEdits"}
}`)
	write(t, filepath.Join(defaults, "CLAUDE.md"), "from defaults\n")
	write(t, filepath.Join(defaults, "skills", "custom", "SKILL.md"), "custom skill\n")
	write(t, filepath.Join(defaults, ".DS_Store"), "junk")

	carried, notes, err := ApplyDefaults(defaults, persisted)
	if err != nil {
		t.Fatalf("ApplyDefaults: %v", err)
	}
	if len(notes) != 0 {
		t.Errorf("notes = %v, want none", notes)
	}
	wantCarried := []string{"CLAUDE.md", "settings.json", "skills/custom/SKILL.md"}
	if !slices.Equal(carried, wantCarried) {
		t.Errorf("carried = %v, want %v", carried, wantCarried)
	}

	settings := readJSON(t, filepath.Join(persisted, "settings.json"))
	if settings["model"] != "sonnet" {
		t.Errorf("model = %v, want sonnet preserved", settings["model"])
	}
	if settings["theme"] != "dark" {
		t.Errorf("theme = %v, want dark from defaults", settings["theme"])
	}
	if _, ok := settings["enabledPlugins"]; !ok {
		t.Errorf("enabledPlugins lost after defaults merge: %v", settings)
	}
	perms, ok := settings["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("permissions = %T, want object", settings["permissions"])
	}
	if perms["defaultMode"] != "acceptEdits" {
		t.Errorf("permissions.defaultMode = %v, want acceptEdits", perms["defaultMode"])
	}
	if _, ok := perms["allow"]; !ok {
		t.Errorf("permissions.allow lost during deep merge: %v", perms)
	}

	claudeMD, err := os.ReadFile(filepath.Join(persisted, "CLAUDE.md"))
	if err != nil || string(claudeMD) != "from defaults\n" {
		t.Errorf("CLAUDE.md = %q, %v, want from defaults", claudeMD, err)
	}
	skill, err := os.ReadFile(filepath.Join(persisted, "skills", "custom", "SKILL.md"))
	if err != nil || string(skill) != "custom skill\n" {
		t.Errorf("skill = %q, %v", skill, err)
	}
}

func TestApplyDefaultsMissingDirIsNoOp(t *testing.T) {
	persisted := t.TempDir()
	carried, notes, err := ApplyDefaults(filepath.Join(t.TempDir(), "absent"), persisted)
	if err != nil {
		t.Fatalf("ApplyDefaults: %v", err)
	}
	if len(carried) != 0 || len(notes) != 0 {
		t.Fatalf("carried=%v notes=%v, want empty", carried, notes)
	}
}

func TestApplyDefaultsSkipsSourceSymlinksAndBlocksDestinationEscape(t *testing.T) {
	base := t.TempDir()
	defaults := filepath.Join(base, "defaults")
	persisted := filepath.Join(base, "persisted")
	outside := filepath.Join(base, "outside.txt")
	write(t, outside, "secret\n")
	write(t, filepath.Join(defaults, "ok.txt"), "ok\n")
	if err := os.Symlink(outside, filepath.Join(defaults, "link.txt")); err != nil {
		t.Fatal(err)
	}

	carried, notes, err := ApplyDefaults(defaults, persisted)
	if err != nil {
		t.Fatalf("ApplyDefaults: %v", err)
	}
	if !slices.Equal(carried, []string{"ok.txt"}) {
		t.Errorf("carried = %v, want [ok.txt]", carried)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "skipped symlink link.txt") {
		t.Errorf("notes = %v, want symlink skip note", notes)
	}
	if _, err := os.Stat(filepath.Join(persisted, "link.txt")); !os.IsNotExist(err) {
		t.Errorf("link.txt should not be copied")
	}

	// Destination symlink escape must fail.
	if err := os.Remove(filepath.Join(persisted, "ok.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "outside.txt"), filepath.Join(persisted, "ok.txt")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ApplyDefaults(defaults, persisted); err == nil {
		t.Fatal("ApplyDefaults = nil, want error for escaping destination symlink")
	}
	data, err := os.ReadFile(outside)
	if err != nil || string(data) != "secret\n" {
		t.Fatalf("outside = %q, %v, want untouched", data, err)
	}
}

func TestListDefaultFiles(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "b.txt"), "b")
	write(t, filepath.Join(dir, "a", "c.txt"), "c")
	write(t, filepath.Join(dir, ".DS_Store"), "x")

	files, err := ListDefaultFiles(dir)
	if err != nil {
		t.Fatalf("ListDefaultFiles: %v", err)
	}
	want := []string{"a/c.txt", "b.txt"}
	if !slices.Equal(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
}

func TestApplyDefaultsPreservesMalformedDestinationJSON(t *testing.T) {
	defaults := t.TempDir()
	persisted := t.TempDir()
	broken := "{not json\n"
	write(t, filepath.Join(defaults, "settings.json"), `{"theme": "dark"}`)
	write(t, filepath.Join(persisted, "settings.json"), broken)

	if _, _, err := ApplyDefaults(defaults, persisted); err == nil {
		t.Fatal("ApplyDefaults = nil, want error for malformed destination JSON")
	}
	got, err := os.ReadFile(filepath.Join(persisted, "settings.json"))
	if err != nil || string(got) != broken {
		t.Fatalf("settings.json = %q, %v, want untouched %q", got, err, broken)
	}
}
