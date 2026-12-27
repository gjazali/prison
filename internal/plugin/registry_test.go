package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"prison/internal/state"
)

const codexManifest = `
[inmate]
name = "codex"
description = "a second inmate"
aliases = ["cx"]
[command]
run = "codex"
[persist]
paths = ["/home/dev/.codex"]
`

func bundledFS() fstest.MapFS {
	return fstest.MapFS{
		"claude/inmate.toml": &fstest.MapFile{Data: []byte(claudeManifest)},
		"claude/Dockerfile":  &fstest.MapFile{Data: []byte("FROM base\n")},
		"notes.md":           &fstest.MapFile{Data: []byte("not an inmate\n")},
	}
}

func installInmate(t *testing.T, installDir, name, manifest string) string {
	t.Helper()
	directory := filepath.Join(installDir, name)
	write(t, filepath.Join(directory, ManifestFileName), manifest)
	write(t, filepath.Join(directory, "Dockerfile"), "FROM base\n")
	return directory
}

func testRegistry(t *testing.T) (*Registry, string, string) {
	t.Helper()
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return NewRegistry(bundledFS(), root), root.InmatesDir(), root.TrustDir()
}

func approveInstalled(t *testing.T, registry *Registry, name string) {
	t.Helper()
	inmate, err := registry.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := TreeHash(inmate.FS)
	if err != nil {
		t.Fatal(err)
	}
	err = registry.root.SaveTrustRecord("inmate", name, &TrustRecord{
		Hash:      hash,
		OriginURL: "https://example.com/codex.git",
		OriginRef: "v1",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRegistryListsBundledAndInstalled(t *testing.T) {
	registry, installDir, _ := testRegistry(t)
	installInmate(t, installDir, "codex", codexManifest)

	inmates, err := registry.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(inmates) != 2 {
		t.Fatalf("len(List) = %d, want 2", len(inmates))
	}
	if inmates[0].Name != "claude" || !inmates[0].Bundled || !inmates[0].Trusted {
		t.Errorf("List[0] = %+v, want the bundled claude", inmates[0])
	}
	if inmates[0].Command.Run != "claude" {
		t.Errorf("command.run = %q, want claude", inmates[0].Command.Run)
	}
	if inmates[1].Name != "codex" || inmates[1].Bundled || inmates[1].Trusted {
		t.Errorf("List[1] = %+v, want an unapproved installed codex",
			inmates[1])
	}
	if inmates[1].Dir != filepath.Join(installDir, "codex") {
		t.Errorf("Dir = %q, want %q", inmates[1].Dir,
			filepath.Join(installDir, "codex"))
	}
}

func TestRegistryTrustFollowsContents(t *testing.T) {
	registry, installDir, _ := testRegistry(t)
	directory := installInmate(t, installDir, "codex", codexManifest)
	approveInstalled(t, registry, "codex")

	inmate, err := registry.Get("codex")
	if err != nil {
		t.Fatal(err)
	}
	if !inmate.Trusted {
		t.Fatal("Trusted = false, want true")
	}
	if url, ref := inmate.Origin(); url == "" || ref != "v1" {
		t.Errorf("Origin = %q, %q, want a URL and v1", url, ref)
	}
	if _, err := registry.Load([]string{"codex", "codex"}); err != nil {
		t.Errorf("Load: %v", err)
	}

	write(t, filepath.Join(directory, "Dockerfile"), "FROM base\nRUN echo new\n")
	if _, err := registry.Load([]string{"codex"}); err == nil {
		t.Fatal("Load = nil, want an error")
	} else if !strings.Contains(err.Error(), "prison inmate trust codex") {
		t.Errorf("Load = %v, want \"prison inmate trust codex\"", err)
	}
}

func TestRegistryLoadOrdersAndDeduplicates(t *testing.T) {
	registry, installDir, _ := testRegistry(t)
	installInmate(t, installDir, "codex", codexManifest)
	approveInstalled(t, registry, "codex")

	loaded, err := registry.Load([]string{"codex", "claude", "codex"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded) != 2 || loaded[0].Name != "codex" || loaded[1].Name != "claude" {
		t.Errorf("Load = %v, want [codex claude]", names(loaded))
	}
	_, err = registry.Load([]string{"nothing"})
	if err == nil || !strings.Contains(err.Error(), "claude, codex") {
		t.Errorf("Load = %v, want \"claude, codex\"", err)
	}
}

func names(inmates []*Inmate) []string {
	listed := make([]string, 0, len(inmates))
	for _, inmate := range inmates {
		listed = append(listed, inmate.Name)
	}
	return listed
}

func TestRegistryShadowsInstalledCopy(t *testing.T) {
	registry, installDir, _ := testRegistry(t)
	installInmate(t, installDir, "claude", claudeManifest)

	inmates, err := registry.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(inmates) != 2 {
		t.Fatalf("len(List) = %d, want 2", len(inmates))
	}
	if !inmates[0].Bundled || inmates[0].Problem != nil {
		t.Errorf("List[0] = %+v, want the bundled copy with no problem",
			inmates[0])
	}
	if inmates[1].Problem == nil || !strings.Contains(inmates[1].Problem.Error(), "bundled inmate") {
		t.Errorf("List[1].Problem = %v, want \"bundled inmate\"",
			inmates[1].Problem)
	}
	found, err := registry.Get("claude")
	if err != nil {
		t.Fatal(err)
	}
	if !found.Bundled {
		t.Error("Get(claude).Bundled = false, want true")
	}
}

func TestRegistryReportsBrokenManifests(t *testing.T) {
	registry, installDir, _ := testRegistry(t)
	installInmate(t, installDir, "broken", "[inmate]\nname = \"broken\"\n")
	installInmate(t, installDir, "misnamed", codexManifest)
	if err := os.MkdirAll(filepath.Join(installDir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	inmates, err := registry.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(inmates) != 3 {
		t.Fatalf("List = %v, want broken, claude, and misnamed",
			names(inmates))
	}
	broken, err := registry.Get("broken")
	if err != nil {
		t.Fatal(err)
	}
	if broken.Problem == nil || !strings.Contains(broken.Problem.Error(), "command.run") {
		t.Errorf("broken.Problem = %v, want \"command.run\"", broken.Problem)
	}
	misnamed, err := registry.Get("misnamed")
	if err != nil {
		t.Fatal(err)
	}
	if misnamed.Problem == nil || !strings.Contains(misnamed.Problem.Error(), "directory") {
		t.Errorf("misnamed.Problem = %v, want \"directory\"",
			misnamed.Problem)
	}
	if _, err := registry.Load([]string{"broken"}); err == nil {
		t.Error("Load(broken) = nil, want an error")
	}
}

func TestRegistryResolvesAliases(t *testing.T) {
	registry, installDir, _ := testRegistry(t)
	installInmate(t, installDir, "codex", codexManifest)
	approveInstalled(t, registry, "codex")

	inmate, err := registry.Get("cx")
	if err != nil {
		t.Fatalf("Get(cx): %v", err)
	}
	if inmate.Name != "codex" {
		t.Errorf("Get(\"cx\") = %q, want codex", inmate.Name)
	}
	loaded, err := registry.Load([]string{"cx", "codex"})
	if err != nil || len(loaded) != 1 {
		t.Errorf("Load(cx, codex) = %v, %v, want [codex]",
			names(loaded), err)
	}

	installInmate(t, installDir, "cursor",
		strings.ReplaceAll(codexManifest, "codex", "cursor"))
	_, err = registry.Get("cx")
	if err == nil || !strings.Contains(err.Error(), "codex and cursor") {
		t.Errorf("Get(cx) = %v, want \"codex and cursor\"", err)
	}

	installInmate(t, installDir, "cx", strings.Replace(
		strings.ReplaceAll(codexManifest, "codex", "cx"),
		"aliases = [\"cx\"]\n", "", 1))
	inmate, err = registry.Get("cx")
	if err != nil {
		t.Fatalf("Get(cx): %v", err)
	}
	if inmate.Name != "cx" || inmate.Problem != nil {
		t.Errorf("Get(\"cx\") = %q, %v, want cx, nil",
			inmate.Name, inmate.Problem)
	}
}

func TestRegistryLoadsPinnedVersions(t *testing.T) {
	registry, installDir, _ := testRegistry(t)
	pinnedManifest := strings.Replace(codexManifest,
		"[command]\n", "[image]\nversion_arg = \"CODEX_VERSION\"\n\n[command]\n", 1)
	installInmate(t, installDir, "codex", pinnedManifest)
	approveInstalled(t, registry, "codex")

	loaded, err := registry.Load([]string{"cx:1.2.3"})
	if err != nil {
		t.Fatalf("Load(cx:1.2.3): %v", err)
	}
	if len(loaded) != 1 || loaded[0].Name != "codex" || loaded[0].Version != "1.2.3" {
		t.Fatalf("loaded = %+v", loaded)
	}

	// Bundled test claude has no version_arg.
	if _, err := registry.Load([]string{"claude:1.0.0"}); err == nil ||
		!strings.Contains(err.Error(), "does not support version pinning") {
		t.Errorf("Load(claude:1.0.0) = %v, want version pinning error", err)
	}

	if _, err := registry.Load([]string{"codex:1.0.0", "cx:2.0.0"}); err == nil ||
		!strings.Contains(err.Error(), "two versions") {
		t.Errorf("Load(conflicting versions) = %v, want conflict error", err)
	}
}

func TestRegistryTrustRecordPermissionsAndReadErrorSurface(t *testing.T) {
	registry, installDir, trustDir := testRegistry(t)
	directory := installInmate(t, installDir, "codex", codexManifest)
	approveInstalled(t, registry, "codex")

	// Leftover dot-prefixed directories do not break registry listing.
	installInmate(t, installDir, ".install-leftover", codexManifest)

	trustFile := filepath.Join(trustDir, "inmates", "codex.json")
	info, err := os.Stat(trustFile)
	if err != nil {
		t.Fatalf("stat %s: %v", trustFile, err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("trust record mode = %o, want 600", mode)
	}
	dirInfo, err := os.Stat(filepath.Dir(trustFile))
	if err != nil {
		t.Fatalf("stat %s: %v", filepath.Dir(trustFile), err)
	}
	if mode := dirInfo.Mode().Perm(); mode != 0o700 {
		t.Errorf("trust directory mode = %o, want 700", mode)
	}

	if os.Geteuid() == 0 {
		t.Skip("root can read files with mode 000")
	}
	unreadable := filepath.Join(directory, "secret.txt")
	write(t, unreadable, "hidden")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

	inmate, err := registry.Get("codex")
	if err != nil {
		t.Fatalf("Get(codex): %v", err)
	}
	if inmate.Problem == nil {
		t.Fatal("inmate.Problem = nil for unreadable file, want read error")
	}
	_, err = registry.Load([]string{"codex"})
	if err == nil || !strings.Contains(err.Error(), "cannot be used") {
		t.Fatalf("Load(codex) = %v, want cannot be used error", err)
	}
	if strings.Contains(err.Error(), "changed after approval") {
		t.Fatalf("Load(codex) falsely reported tampering: %v", err)
	}
}
