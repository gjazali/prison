package cli

import (
	"bytes"
	"strings"
	"testing"

	"prison/internal/plugin"
	"prison/internal/session"
)

func TestWriteSessionLinesShowsInmateAliases(t *testing.T) {
	claude := &plugin.Inmate{Name: "claude-code"}
	claude.Inmate.Aliases = []string{"claude"}
	claude.Command.Run = "claude"

	cursor := &plugin.Inmate{Name: "cursor-cli"}
	cursor.Inmate.Aliases = []string{"cursor-agent", "agent"}
	cursor.Command.Run = "agent --disable-auto-update"

	codex := &plugin.Inmate{Name: "codex"}
	codex.Command.Run = "codex"

	missing := &plugin.Inmate{Name: "kiro-cli"}
	missing.Inmate.Aliases = []string{"kiro"}
	missing.Command.Run = "kiro-cli"

	current := &session.Session{
		Inmates: []*plugin.Inmate{claude, cursor, codex, missing},
	}
	result := &session.UpResult{
		Probe: session.ProbeResult{
			Commands: map[string]bool{
				"claude": true,
				"agent":  true,
				"codex":  true,
			},
		},
	}

	var out bytes.Buffer
	writeSessionLines(&out, current, result)

	want := "\n" +
		"  prison claude-code  session with claude-code (alias: prison claude)\n" +
		"  prison cursor-cli   session with cursor-cli (aliases: prison cursor-agent, prison agent)\n" +
		"  prison codex        session with codex\n" +
		"  prison shell        interactive shell\n"
	if out.String() != want {
		t.Fatalf("writeSessionLines =\n%q\nwant:\n%q", out.String(), want)
	}
}

func TestInmateListShowsAliasesColumn(t *testing.T) {
	t.Setenv("PRISON_ROOT", t.TempDir())

	command := newRootCommand()
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetArgs([]string{"inmate", "list"})
	if err := command.Execute(); err != nil {
		t.Fatalf("prison inmate list: %v", err)
	}

	output := out.String()
	for _, want := range []string{
		"NAME",
		"ALIASES",
		"claude-code",
		"claude",
		"cursor-cli",
		"cursor-agent, agent",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("expected %q in inmate list output:\n%s", want, output)
		}
	}
}

func TestFormatWizardInmateChoiceIncludesAliases(t *testing.T) {
	claude := &plugin.Inmate{Name: "claude-code"}
	claude.Inmate.Description = "claude.ai"
	claude.Inmate.Aliases = []string{"claude"}
	if got := formatWizardInmateChoice(claude); got != "claude-code (claude.ai; alias: claude)" {
		t.Fatalf("got %q", got)
	}

	cursor := &plugin.Inmate{Name: "cursor-cli"}
	cursor.Inmate.Description = "cursor.com"
	cursor.Inmate.Aliases = []string{"cursor-agent", "agent"}
	if got := formatWizardInmateChoice(cursor); got != "cursor-cli (cursor.com; aliases: cursor-agent, agent)" {
		t.Fatalf("got %q", got)
	}

	codex := &plugin.Inmate{Name: "codex"}
	codex.Inmate.Description = "openai.com"
	if got := formatWizardInmateChoice(codex); got != "codex (openai.com)" {
		t.Fatalf("got %q", got)
	}
}
