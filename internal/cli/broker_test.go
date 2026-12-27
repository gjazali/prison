package cli

import (
	"bytes"
	"strings"
	"testing"

	"prison/internal/session"
	"prison/internal/ui"
)

func TestBrokerAllowLoopbackEgress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", false},
		{"0", false},
		{"false", false},
		{"no", false},
		{"1", true},
		{"true", true},
		{"YES", true},
	} {
		env := &session.Environment{
			LookupEnv: func(name string) (string, bool) {
				if name == "PRISON_ALLOW_LOOPBACK_EGRESS" {
					return tc.value, true
				}
				return "", false
			},
		}
		if got := env.AllowLoopbackEgress(); got != tc.want {
			t.Errorf("AllowLoopbackEgress(%q) = %v, want %v",
				tc.value, got, tc.want)
		}
	}
}

type nonComparableWriter func([]byte) (int, error)

func (w nonComparableWriter) Write(p []byte) (int, error) {
	return w(p)
}

func TestExecuteWithConfigHandlesNonComparableWriterAndNilBroker(t *testing.T) {
	t.Parallel()
	var out, errBuf bytes.Buffer
	console := ui.NewConsole(
		strings.NewReader(""),
		nonComparableWriter(out.Write),
		nonComparableWriter(errBuf.Write),
	)
	cfg := Config{
		Version: "test-version",
		Console: console,
		EnvironmentFactory: func(c *ui.Console) (*session.Environment, error) {
			return &session.Environment{
				Version: "test-version",
				IO:      c,
			}, nil
		},
	}
	if code := ExecuteWithConfig([]string{"broker", "status"}, cfg); code != 0 {
		t.Fatalf("broker status exit = %d, stderr = %q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "the broker is not running") {
		t.Fatalf("broker status out = %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := ExecuteWithConfig([]string{"broker", "stop"}, cfg); code != 0 {
		t.Fatalf("broker stop exit = %d, stderr = %q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "no broker is running") {
		t.Fatalf("broker stop out = %q", out.String())
	}

	errBuf.Reset()
	if code := ExecuteWithConfig([]string{"broker", "log", "--limit", "0"}, cfg); code != 1 {
		t.Fatalf("broker log --limit 0 exit = %d, want 1", code)
	}
	if !strings.Contains(errBuf.String(), "error: `--limit` must be at least 1") {
		t.Fatalf("stderr = %q", errBuf.String())
	}

	errBuf.Reset()
	if code := ExecuteWithConfig([]string{"secret", "log", "--limit", "0"}, cfg); code != 1 {
		t.Fatalf("secret log --limit 0 exit = %d, want 1", code)
	}
	if !strings.Contains(errBuf.String(), "error: `--limit` must be at least 1") {
		t.Fatalf("secret log stderr = %q", errBuf.String())
	}

	errBuf.Reset()
	if code := ExecuteWithConfig([]string{"secret", "log", "--limit", "-5"}, cfg); code != 1 {
		t.Fatalf("secret log --limit -5 exit = %d, want 1", code)
	}
	if !strings.Contains(errBuf.String(), "error: `--limit` must be at least 1") {
		t.Fatalf("secret log negative stderr = %q", errBuf.String())
	}
}
