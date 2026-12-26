package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"prison/internal/config"
	"prison/internal/ui"
)

func TestConfigInitRequiresTerminal(t *testing.T) {
	t.Parallel()
	harness := newTestCLI(t, testCLIOptions{})
	_, _, err := harness.run(t, "config", "init")
	if err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("config init without terminal = %v", err)
	}
}

func TestConfigInitWizardCreatesAndTrustsProjectConfig(t *testing.T) {
	t.Parallel()
	projectDir := filepath.Join(t.TempDir(), "myapp")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newTestCLI(t, testCLIOptions{WorkDir: projectDir})

	var out, prompts bytes.Buffer
	console := ui.NewConsole(nil, &out, &prompts)
	environment, err := harness.loadEnvironment(console)
	if err != nil {
		t.Fatalf("loadEnvironment: %v", err)
	}
	available, err := usableInmates(environment.Registry)
	if err != nil {
		t.Fatalf("usableInmates: %v", err)
	}
	if len(available) < 2 {
		t.Fatalf("expected at least two bundled inmates, got %d",
			len(available))
	}
	firstInmate := available[0].Name
	secondInmate := available[1].Name

	// Answers:
	// 1. inmates: choice "1" + pinned second inmate
	// 2. ports: "3000, 8080"
	// 3. sudo: "y"
	// 4. shadow: ".venv, node_modules"
	// 5. egress: "api.example.com, example.org:8081"
	// 6. write prison.toml? -> "y"
	// 7. trust prison.toml now? -> "y"
	input := strings.Join([]string{
		"1, " + secondInmate + ":1.2.3",
		"3000, 8080",
		"y",
		".venv, node_modules",
		"api.example.com, example.org:8081",
		"y",
		"y",
		"",
	}, "\n")
	environment.IO = ui.NewConsole(strings.NewReader(input), &out, &prompts)

	err = runConfigInitWizard(
		context.Background(), environment, projectDir,
		&configInitOptions{noDetect: true},
	)
	if err != nil {
		t.Fatalf("runConfigInitWizard: %v\nprompts:\n%s\nout:\n%s",
			err, prompts.String(), out.String())
	}

	configPath := filepath.Join(projectDir, "prison.toml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read prison.toml: %v", err)
	}
	loaded, err := config.LoadProject(configPath, data)
	if err != nil {
		t.Fatalf("LoadProject: %v\n%s", err, data)
	}

	wantInmates := []string{firstInmate, secondInmate + ":1.2.3"}
	if loaded.Prison.Inmates == nil ||
		!slices.Equal(*loaded.Prison.Inmates, wantInmates) {
		t.Fatalf("inmates = %v, want %v", loaded.Prison.Inmates, wantInmates)
	}
	if loaded.Box.Ports == nil ||
		!slices.Equal(*loaded.Box.Ports, []int{3000, 8080}) {
		t.Fatalf("ports = %v, want [3000 8080]", loaded.Box.Ports)
	}
	if loaded.Box.Sudo == nil || !*loaded.Box.Sudo {
		t.Fatalf("sudo = %v, want true", loaded.Box.Sudo)
	}
	if !slices.Equal(loaded.Box.Shadow, []string{".venv", "node_modules"}) {
		t.Fatalf("shadow = %v", loaded.Box.Shadow)
	}
	if !slices.Equal(loaded.Egress.Hosts,
		[]string{"api.example.com", "example.org:8081"}) {
		t.Fatalf("egress = %v", loaded.Egress.Hosts)
	}

	opened, err := environment.Open(projectDir)
	if err != nil {
		t.Fatalf("environment.Open: %v", err)
	}
	if !opened.ConfigTrusted {
		t.Fatalf("ConfigTrusted = false, want true")
	}
	sum := sha256.Sum256(data)
	if opened.Record.TrustedConfigSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("TrustedConfigSHA256 = %q, want %q",
			opened.Record.TrustedConfigSHA256, hex.EncodeToString(sum[:]))
	}
}

func TestConfigInitWizardRecoversFromInvalidInputs(t *testing.T) {
	t.Parallel()
	projectDir := filepath.Join(t.TempDir(), "retry-app")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newTestCLI(t, testCLIOptions{WorkDir: projectDir})

	input := strings.Join([]string{
		"999",                 // out of range inmate choice
		"unknown-inmate",      // unknown inmate name
		"none",                // valid: []
		"99999",               // invalid port
		"none",                // valid: []
		"n",                   // sudo = false (omitted on new file)
		".git",                // invalid shadow path
		"dist",                // valid shadow path
		"https://bad.example", // invalid egress host (scheme not allowed)
		"good.example.com",    // valid egress host
		"y",                   // write prison.toml
		"n",                   // decline trust
		"",
	}, "\n")

	var out, prompts bytes.Buffer
	console := ui.NewConsole(strings.NewReader(input), &out, &prompts)
	environment, err := harness.loadEnvironment(console)
	if err != nil {
		t.Fatalf("loadEnvironment: %v", err)
	}
	err = runConfigInitWizard(
		context.Background(), environment, projectDir,
		&configInitOptions{noDetect: true},
	)
	if err != nil {
		t.Fatalf("runConfigInitWizard: %v", err)
	}

	promptText := prompts.String()
	for _, wantErr := range []string{
		"invalid inmates:",
		"invalid ports:",
		"invalid shadow directories:",
		"invalid egress host:",
	} {
		if !strings.Contains(promptText, wantErr) {
			t.Fatalf("expected %q in prompts:\n%s", wantErr, promptText)
		}
	}
	if !strings.Contains(out.String(), "Run `prison trust` to approve it") {
		t.Fatalf("expected trust reminder in output:\n%s", out.String())
	}

	data, err := os.ReadFile(filepath.Join(projectDir, "prison.toml"))
	if err != nil {
		t.Fatalf("read prison.toml: %v", err)
	}
	loaded, err := config.LoadProject("prison.toml", data)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if loaded.Prison.Inmates == nil || len(*loaded.Prison.Inmates) != 0 {
		t.Fatalf("inmates = %v, want []", loaded.Prison.Inmates)
	}
	if loaded.Box.Ports == nil || len(*loaded.Box.Ports) != 0 {
		t.Fatalf("ports = %v, want []", loaded.Box.Ports)
	}
	if loaded.Box.Sudo != nil {
		t.Fatalf("sudo = %v, want nil (omitted)", loaded.Box.Sudo)
	}
	if !slices.Equal(loaded.Box.Shadow, []string{"dist"}) {
		t.Fatalf("shadow = %v", loaded.Box.Shadow)
	}
	if !slices.Equal(loaded.Egress.Hosts, []string{"good.example.com"}) {
		t.Fatalf("egress = %v", loaded.Egress.Hosts)
	}

	opened, err := environment.Open(projectDir)
	if err != nil {
		t.Fatalf("environment.Open: %v", err)
	}
	if opened.ConfigTrusted {
		t.Fatalf("ConfigTrusted = true after declining trust, want false")
	}
}

func TestConfigInitWizardUpdatesExistingAndIntegratesEcosystems(t *testing.T) {
	t.Parallel()
	catalogDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "existing-app")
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
hosts = ["registry.npmjs.org"]
docs = ["pnpm.io"]
`)
	writeTestFile(t, filepath.Join(projectDir, "pnpm-lock.yaml"),
		"lockfileVersion: 9\n")

	initial := `# Keep this comment
[box]
cpus = 4
sudo = true

[environment]
MODE = "local"
`
	configPath := filepath.Join(projectDir, "prison.toml")
	writeTestFile(t, configPath, initial)

	input := strings.Join([]string{
		"y",
		"",
		"5173",
		"n",
		".turbo",
		"api.example.com",
		"y",
		"n",
		"",
	}, "\n")

	var out, prompts bytes.Buffer
	console := ui.NewConsole(strings.NewReader(input), &out, &prompts)
	harness := newTestCLI(t, testCLIOptions{WorkDir: projectDir})
	environment, err := harness.loadEnvironment(console)
	if err != nil {
		t.Fatalf("loadEnvironment: %v", err)
	}

	err = runConfigInitWizard(
		context.Background(), environment, projectDir,
		&configInitOptions{source: catalogDir, noDocs: true},
	)
	if err != nil {
		t.Fatalf("runConfigInitWizard: %v\nprompts:\n%s",
			err, prompts.String())
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read prison.toml: %v", err)
	}
	text := string(data)
	if !strings.Contains(text, "# Keep this comment") {
		t.Fatalf("comment not preserved:\n%s", text)
	}
	if strings.Contains(text, "pnpm.io") {
		t.Fatalf("--no-docs should omit pnpm.io:\n%s", text)
	}

	loaded, err := config.LoadProject(configPath, data)
	if err != nil {
		t.Fatalf("LoadProject: %v\n%s", err, text)
	}
	if loaded.Box.CPUs == nil || *loaded.Box.CPUs != 4 {
		t.Fatalf("cpus = %v, want 4", loaded.Box.CPUs)
	}
	if loaded.Environment["MODE"] != "local" {
		t.Fatalf("environment = %v", loaded.Environment)
	}
	if loaded.Box.Ports == nil || !slices.Equal(*loaded.Box.Ports, []int{5173}) {
		t.Fatalf("ports = %v, want [5173]", loaded.Box.Ports)
	}
	if loaded.Box.Sudo == nil || *loaded.Box.Sudo {
		t.Fatalf("sudo = %v, want false", loaded.Box.Sudo)
	}
	if !slices.Equal(loaded.Box.Shadow, []string{"node_modules", ".turbo"}) {
		t.Fatalf("shadow = %v", loaded.Box.Shadow)
	}
	if !slices.Equal(loaded.Setup.Commands,
		[]string{"pnpm install --frozen-lockfile"}) {
		t.Fatalf("setup = %v", loaded.Setup.Commands)
	}
	if !slices.Equal(loaded.Checkpoint.Ignore, []string{".pnpm-store/"}) {
		t.Fatalf("ignore = %v", loaded.Checkpoint.Ignore)
	}
	if !slices.Equal(loaded.Egress.Hosts,
		[]string{"registry.npmjs.org", "api.example.com"}) {
		t.Fatalf("egress = %v", loaded.Egress.Hosts)
	}
}

func TestRenderProposedConfigUsesDiffToolForNewAndExisting(t *testing.T) {
	t.Parallel()
	harness := newTestCLI(t, testCLIOptions{
		Env: map[string]string{
			"PRISON_DIFF_TOOL": "sed 's/^/DIFFTOOL: /'",
		},
	})
	var errBuf bytes.Buffer
	environment, err := harness.loadEnvironment(
		ui.NewConsole(nil, nil, &errBuf))
	if err != nil {
		t.Fatalf("loadEnvironment: %v", err)
	}

	proposed := []byte("[box]\nsudo = true\n")
	var newOut bytes.Buffer
	renderProposedConfig(
		ui.NewConsole(nil, &newOut, &errBuf),
		environment, nil, proposed, false, true)
	gotNew := newOut.String()
	for _, want := range []string{
		"proposed prison.toml:",
		"DIFFTOOL: --- /dev/null",
		"DIFFTOOL: +++ prison.toml",
		"DIFFTOOL: +sudo = true",
	} {
		if !strings.Contains(gotNew, want) {
			t.Fatalf("new file diff output missing %q:\n%s", want, gotNew)
		}
	}

	existing := []byte("[box]\nsudo = false\n")
	var updateOut bytes.Buffer
	renderProposedConfig(
		ui.NewConsole(nil, &updateOut, &errBuf),
		environment, existing, proposed, true, true)
	gotUpdate := updateOut.String()
	for _, want := range []string{
		"DIFFTOOL: --- prison.toml (current)",
		"DIFFTOOL: +++ prison.toml (proposed)",
		"DIFFTOOL: -sudo = false",
		"DIFFTOOL: +sudo = true",
	} {
		if !strings.Contains(gotUpdate, want) {
			t.Fatalf("existing file diff output missing %q:\n%s",
				want, gotUpdate)
		}
	}
}

func TestConfigInitWizardAbortsOnEOF(t *testing.T) {
	t.Parallel()
	t.Run("EOF at early prompt aborts without writing", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			input string
		}{
			{"inmates prompt", ""},
			{"shadow prompt", "\n\nn\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				projectDir := filepath.Join(t.TempDir(), "eof-early")
				if err := os.MkdirAll(projectDir, 0o755); err != nil {
					t.Fatal(err)
				}
				harness := newTestCLI(t, testCLIOptions{WorkDir: projectDir})
				var out, prompts bytes.Buffer
				console := ui.NewConsole(
					strings.NewReader(tc.input), &out, &prompts)
				environment, err := harness.loadEnvironment(console)
				if err != nil {
					t.Fatalf("loadEnvironment: %v", err)
				}
				err = runConfigInitWizard(
					context.Background(), environment, projectDir,
					&configInitOptions{noDetect: true},
				)
				if err == nil {
					t.Fatalf("runConfigInitWizard(EOF at %s) = nil, want error",
						tc.name)
				}
				if _, statErr := os.Stat(
					filepath.Join(projectDir, "prison.toml")); !os.IsNotExist(statErr) {
					t.Fatalf("prison.toml was created on EOF: %v", statErr)
				}
			})
		}
	})

	t.Run("EOF at write prompt does not write prison.toml", func(t *testing.T) {
		t.Parallel()
		projectDir := filepath.Join(t.TempDir(), "eof-write")
		if err := os.MkdirAll(projectDir, 0o755); err != nil {
			t.Fatal(err)
		}
		harness := newTestCLI(t, testCLIOptions{WorkDir: projectDir})
		input := strings.Join([]string{
			"none",
			"none",
			"n",
			"dist",
			"",
		}, "\n") + "\n"
		var out, prompts bytes.Buffer
		console := ui.NewConsole(strings.NewReader(input), &out, &prompts)
		environment, err := harness.loadEnvironment(console)
		if err != nil {
			t.Fatalf("loadEnvironment: %v", err)
		}
		err = runConfigInitWizard(
			context.Background(), environment, projectDir,
			&configInitOptions{noDetect: true},
		)
		if err == nil {
			t.Fatal("runConfigInitWizard(EOF) = nil, want error")
		}
		if _, statErr := os.Stat(filepath.Join(projectDir, "prison.toml")); !os.IsNotExist(statErr) {
			t.Fatalf("prison.toml was created on EOF: %v", statErr)
		}
	})

	t.Run("EOF at trust prompt writes without trusting", func(t *testing.T) {
		t.Parallel()
		projectDir := filepath.Join(t.TempDir(), "eof-trust")
		if err := os.MkdirAll(projectDir, 0o755); err != nil {
			t.Fatal(err)
		}
		harness := newTestCLI(t, testCLIOptions{WorkDir: projectDir})
		input := strings.Join([]string{
			"none",
			"none",
			"n",
			"dist",
			"",
			"y",
		}, "\n") + "\n"
		var out, prompts bytes.Buffer
		console := ui.NewConsole(strings.NewReader(input), &out, &prompts)
		environment, err := harness.loadEnvironment(console)
		if err != nil {
			t.Fatalf("loadEnvironment: %v", err)
		}
		err = runConfigInitWizard(
			context.Background(), environment, projectDir,
			&configInitOptions{noDetect: true},
		)
		if err == nil {
			t.Fatal("runConfigInitWizard(EOF at trust) = nil, want error")
		}
		opened, err := environment.Open(projectDir)
		if err != nil {
			t.Fatalf("environment.Open: %v", err)
		}
		if !opened.ConfigPresent {
			t.Fatal("prison.toml was not written")
		}
		if opened.ConfigTrusted {
			t.Fatal("prison.toml was trusted on EOF")
		}
	})
}
