package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/config"
)

func TestEcosystemUpdateListShowAndInit(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	catalogDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "webapp")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}

	writeTestFile(t, filepath.Join(catalogDir, "ecosystems", "pnpm.toml"), `
name = "pnpm"
description = "JavaScript / TypeScript (pnpm)"
group = "javascript-pkg"
priority = 30

[detect]
files = ["pnpm-lock.yaml"]

[box]
shadow = ["node_modules"]

[setup]
commands = ["pnpm install --frozen-lockfile"]

[checkpoint]
ignore = [".pnpm-store/"]

[egress]
hosts = ["registry.npmjs.org", "*.npmjs.org"]
docs = ["pnpm.io"]
`)
	writeTestFile(t, filepath.Join(projectDir, "pnpm-lock.yaml"),
		"lockfileVersion: 9\n")

	harness := newTestCLI(t, testCLIOptions{
		RootDir: stateDir,
		WorkDir: projectDir,
	})

	// Without a catalog, init guides the user to run update.
	if _, _, err := harness.run(t, "ecosystem", "init"); err == nil ||
		!strings.Contains(err.Error(), "prison ecosystem update") {
		t.Fatalf("init without catalog = %v", err)
	}

	// Update from local catalog directory.
	out, _, err := harness.run(t, "ecosystem", "update", catalogDir)
	if err != nil {
		t.Fatalf("ecosystem update: %v", err)
	}
	if !strings.Contains(out, "loaded 1 ecosystem(s)") {
		t.Fatalf("update output = %q", out)
	}

	// List and show.
	out, _, err = harness.run(t, "ecosystem", "list")
	if err != nil {
		t.Fatalf("ecosystem list: %v", err)
	}
	if !strings.Contains(out, "pnpm") {
		t.Fatalf("list output = %q", out)
	}

	out, _, err = harness.run(t, "ecosystem", "show", "pnpm")
	if err != nil {
		t.Fatalf("ecosystem show: %v", err)
	}
	if !strings.Contains(out, "pnpm install --frozen-lockfile") {
		t.Fatalf("show output = %q", out)
	}

	// Dry-run with --no-docs omits documentation hosts.
	out, _, err = harness.run(t, "ecosystem", "init", "--dry-run", "--no-docs")
	if err != nil {
		t.Fatalf("ecosystem init --dry-run --no-docs: %v", err)
	}
	if strings.Contains(out, "pnpm.io") {
		t.Fatalf("--no-docs output included doc host: %s", out)
	}

	// Dry-run does not write prison.toml.
	if _, _, err := harness.run(t, "ecosystem", "init", "--dry-run"); err != nil {
		t.Fatalf("ecosystem init --dry-run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(projectDir, "prison.toml")); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote prison.toml")
	}

	// Apply with --yes writes valid prison.toml.
	if _, _, err := harness.run(t, "ecosystem", "init", "--yes"); err != nil {
		t.Fatalf("ecosystem init --yes: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(projectDir, "prison.toml"))
	if err != nil {
		t.Fatalf("read prison.toml: %v", err)
	}
	loaded, err := config.LoadProject("prison.toml", data)
	if err != nil {
		t.Fatalf("LoadProject: %v\n%s", err, data)
	}
	if len(loaded.Box.Shadow) != 1 || loaded.Box.Shadow[0] != "node_modules" {
		t.Fatalf("loaded.Box.Shadow = %v", loaded.Box.Shadow)
	}

	// Second run reports already up to date.
	out, _, err = harness.run(t, "ecosystem", "init", "--yes")
	if err != nil {
		t.Fatalf("second ecosystem init: %v", err)
	}
	if !strings.Contains(out, "already includes") {
		t.Fatalf("second init output = %q", out)
	}
}
