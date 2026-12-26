package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/config"
	"prison/internal/plugin"
	"prison/internal/ui"
)

func writeTrustFixture(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("cannot write %s: %v", path, err)
	}
	return path
}

func TestUnifiedDifferenceLabelsTheTwoSidesForARenderer(t *testing.T) {
	t.Parallel()
	trusted := writeTrustFixture(t, "trusted.toml", "[box]\nsudo = false\n")
	current := []byte("[box]\nsudo = true\n")
	difference, err := unifiedDifference(trusted, current)
	if err != nil {
		t.Fatalf("unifiedDifference: %v", err)
	}
	header := "--- " + trustedConfigLabel + "\n+++ " + currentConfigLabel + "\n"
	if !strings.HasPrefix(difference, header) {
		t.Errorf("unifiedDifference header = %q, want %q",
			strings.SplitAfterN(difference, "\n", 3)[0], header)
	}
	if !strings.Contains(difference, "+sudo = true") {
		t.Errorf("unifiedDifference = %s, want +sudo = true", difference)
	}
}

func TestUnifiedDifferenceDropsTheHeaderPrisonPrintsItself(t *testing.T) {
	t.Parallel()
	trusted := writeTrustFixture(t, "trusted.toml", "[box]\nsudo = false\n")
	current := []byte("[box]\nsudo = true\n")
	difference, err := unifiedDifference(trusted, current)
	if err != nil {
		t.Fatalf("unifiedDifference: %v", err)
	}
	difference = withoutFileHeader(difference)
	if strings.Contains(difference, trustedConfigLabel) ||
		strings.Contains(difference, currentConfigLabel) {
		t.Errorf("withoutFileHeader = %s, want no file header", difference)
	}
	if !strings.HasPrefix(difference, "@@") {
		t.Errorf("withoutFileHeader starts with %q, want @@",
			strings.SplitAfterN(difference, "\n", 2)[0])
	}
}

func TestUnifiedDifferenceReportsTwoIdenticalFiles(t *testing.T) {
	t.Parallel()
	same := "[box]\nsudo = false\n"
	trusted := writeTrustFixture(t, "trusted.toml", same)
	current := []byte(same)
	if _, err := unifiedDifference(trusted, current); !errors.Is(
		err, errNoDifference) {
		t.Errorf("unifiedDifference error = %v, want errNoDifference", err)
	}
}

func TestUnifiedDifferenceFromDevNullMarksAllLinesAdded(t *testing.T) {
	t.Parallel()
	current := []byte("[box]\nsudo = true\n")
	difference, err := unifiedDifferenceWithLabels(
		os.DevNull, "/dev/null", "prison.toml", current)
	if err != nil {
		t.Fatalf("unifiedDifferenceWithLabels: %v", err)
	}
	header := "--- /dev/null\n+++ prison.toml\n"
	if !strings.HasPrefix(difference, header) {
		t.Errorf("header = %q, want %q", difference, header)
	}
	if !strings.Contains(difference, "+[box]\n+sudo = true\n") {
		t.Errorf("difference = %q, want added lines", difference)
	}
}

func TestWarnAboutWhatTheConfigurationGrantsIncludesPluginsAndMCP(t *testing.T) {
	t.Parallel()
	parsed, err := config.LoadProject("prison.toml", []byte(`
[inmates.claude-code]
plugins = ["ponytail"]

[[mcp.servers]]
name = "linear"
url = "https://mcp.linear.app/mcp"
secret = "linear-token"
`))
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	var errBuf bytes.Buffer
	warnAboutWhatTheConfigurationGrants(
		ui.NewConsole(nil, nil, &errBuf), parsed)
	out := errBuf.String()
	if !strings.Contains(out, "[inmates.*]") {
		t.Errorf("warnings = %q, want [inmates.*] warning", out)
	}
	if !strings.Contains(out, "[[mcp.servers]]") {
		t.Errorf("warnings = %q, want [[mcp.servers]] warning", out)
	}
}

func TestPipeThroughWritersReportsFailureAndAllowsEarlyPagerExit(t *testing.T) {
	t.Parallel()
	var out, errBuf bytes.Buffer
	if err := pipeThroughWriters(
		&out, &errBuf, "exit 2", strings.NewReader("diff\n")); err == nil {
		t.Fatal("pipeThroughWriters(exit 2) = nil, want error")
	}

	out.Reset()
	errBuf.Reset()
	large := strings.Repeat("line of diff output\n", 10000)
	if err := pipeThroughWriters(
		&out, &errBuf, "head -n 1", strings.NewReader(large)); err != nil {
		t.Fatalf("pipeThroughWriters(head -n 1) = %v, want nil on broken pipe",
			err)
	}
	if out.String() != "line of diff output\n" {
		t.Errorf("output = %q, want first line", out.String())
	}
}

func TestAllBuiltInCommandsAreReservedInmateNames(t *testing.T) {
	t.Parallel()
	root := newRootCommand()
	for _, cmd := range root.Commands() {
		if !plugin.IsReservedName(cmd.Name()) {
			t.Errorf("CLI command %q is missing from plugin reservedNames",
				cmd.Name())
		}
		for _, alias := range cmd.Aliases {
			if !plugin.IsReservedName(alias) {
				t.Errorf("CLI command alias %q is missing from plugin reservedNames",
					alias)
			}
		}
	}
}
