package agent

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/machine"
)

func TestReadRequestLine(t *testing.T) {
	line, err := readRequestLine(bufio.NewReader(strings.NewReader("{\"operation\":\"ping\"}\nrest")))
	if err != nil || string(line) != `{"operation":"ping"}` {
		t.Fatalf("readRequestLine() = %q, %v", line, err)
	}
	oversized := strings.Repeat("a", maxAgentRequestBytes+1) + "\n"
	if _, err := readRequestLine(bufio.NewReader(strings.NewReader(oversized))); err == nil {
		t.Fatal("readRequestLine(oversized) = nil error, want error")
	}
	if _, err := readRequestLine(bufio.NewReader(strings.NewReader("no-newline"))); err == nil {
		t.Fatal("readRequestLine(no newline) = nil error, want error")
	}
}

func TestExecEnvironment(t *testing.T) {
	environment := execEnvironment(
		[]string{"PATH=/bin", "PRISON_TOKEN=secret", "LANG=C"},
		machine.ExecRequest{
			UID:         0,
			Environment: []string{"LANG=C.UTF-8", "HOME=/custom"},
		})
	joined := strings.Join(environment, " ")
	if strings.Contains(joined, "PRISON_TOKEN") {
		t.Errorf("environment = %q, want no token", joined)
	}
	for _, want := range []string{"PATH=/bin", "LANG=C.UTF-8",
		"HOME=/custom"} {
		if !strings.Contains(joined, want) {
			t.Errorf("environment = %q, want %q", joined, want)
		}
	}
	if strings.Count(joined, "LANG=") != 1 {
		t.Errorf("environment = %q, want one LANG", joined)
	}
}

func TestEnvironmentValueAndLookPathIn(t *testing.T) {
	env := []string{"PATH=/a", "PATH=/b", "FOO=bar"}
	if got := environmentValue(env, "PATH"); got != "/b" {
		t.Fatalf("environmentValue(PATH) = %q, want /b", got)
	}
	if got := environmentValue(env, "MISSING"); got != "" {
		t.Fatalf("environmentValue(MISSING) = %q, want empty", got)
	}

	dir := t.TempDir()
	exe := filepath.Join(dir, "mytool")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := lookPathIn("mytool", dir); err != nil || got != exe {
		t.Fatalf("lookPathIn(mytool) = %q, %v, want %q", got, err, exe)
	}
	if got, err := lookPathIn("/bin/sh", ""); err != nil || got != "/bin/sh" {
		t.Fatalf("lookPathIn(/bin/sh) = %q, %v", got, err)
	}
	if _, err := lookPathIn("no-such-tool", dir); err == nil {
		t.Fatal("lookPathIn(no-such-tool) = nil, want error")
	}
}
