package verify

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/isolator/isolatortest"
	"prison/internal/session"
	"prison/internal/state"
)

func TestParseProcMount(t *testing.T) {
	t.Parallel()
	mounts := strings.Join([]string{
		"/dev/vda / ext4 rw,relatime 0 0",
		"virtiofs /workspace virtiofs rw 0 0",
		"/dev/vdc /workspace ext4 rw,nosuid,nodev,noatime,discard 0 0",
	}, "\n")
	fsType, opts, found := ParseProcMount(mounts, "/workspace")
	if !found || fsType != "ext4" {
		t.Fatalf("ParseProcMount = %q, %v, %v; want ext4",
			fsType, opts, found)
	}
	if !strings.Contains(strings.Join(opts, ","), "nosuid,nodev") {
		t.Fatalf("opts = %v, want nosuid and nodev", opts)
	}
	if _, _, found := ParseProcMount(mounts, "/missing"); found {
		t.Fatal("ParseProcMount(/missing) = found, want false")
	}
}

func TestRunReportsPassAndFailChecks(t *testing.T) {
	t.Parallel()
	fake := isolatortest.New()
	fake.Networks["prison"] = isolator.NetworkInfo{
		Name:                 "prison",
		Exists:               true,
		HostOnly:             true,
		RequiresHostFirewall: false,
	}
	fake.OnExec = func(_ context.Context, spec isolator.ExecSpec) (int, error) {
		joined := strings.Join(spec.Command, " ")
		switch {
		case joined == "id -u":
			_, _ = fmt.Fprintln(spec.Stdout, "501")
			return 0, nil
		case joined == "cat /proc/mounts":
			_, _ = fmt.Fprintln(spec.Stdout,
				"/dev/vdc /workspace ext4 rw,nosuid,nodev 0 0")
			return 0, nil
		case joined == session.GuestBinary+" ready":
			return 0, nil
		case len(spec.Command) == 3 && spec.Command[0] == "bash":
			snippet := spec.Command[2]
			switch {
			case strings.HasPrefix(snippet, "touch "):
				return 0, nil
			case strings.HasPrefix(snippet, "test -e "):
				return 1, nil
			case strings.Contains(snippet, "curl"):
				return 7, nil
			case strings.Contains(snippet, "iptables"):
				return 1, nil
			}
		}
		return 1, nil
	}

	current := &session.Session{
		Environment: &session.Environment{
			Overrides: &config.Overrides{Network: "prison"},
			Isolator:  fake,
			HomeDir:   "/Users/host",
		},
		Record: &state.ProjectRecord{
			Slug:          "box",
			WorkspaceMode: state.WorkspaceModeHostless,
		},
		BoxName: "box-1234567890ab.prison",
	}

	var streamed []Result
	report := Run(context.Background(), current, func(res Result) {
		streamed = append(streamed, res)
	})
	if report.Failures != 0 {
		t.Fatalf("Failures = %d, want 0; results = %+v",
			report.Failures, report.Results)
	}
	if len(streamed) != 11 || len(report.Results) != 11 {
		t.Fatalf("got %d streamed and %d recorded results, want 11",
			len(streamed), len(report.Results))
	}

	fake.OnExec = func(_ context.Context, spec isolator.ExecSpec) (int, error) {
		if strings.Join(spec.Command, " ") == "id -u" {
			_, _ = fmt.Fprintln(spec.Stdout, "0")
			return 0, nil
		}
		return 1, nil
	}
	failed := Run(context.Background(), current, nil)
	if failed.Failures == 0 {
		t.Fatal("Failures = 0 for root session user, want > 0")
	}
	if failed.Results[0].Property != "session user" ||
		failed.Results[0].Outcome != OutcomeFail {
		t.Fatalf("first result = %+v, want session user FAIL",
			failed.Results[0])
	}
}

func TestRunHostBackedChecksAndFailures(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	if err := os.MkdirAll(
		filepath.Join(projectDir, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(
		filepath.Join(projectDir, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}

	fake := isolatortest.New()
	fake.Networks["prison"] = isolator.NetworkInfo{
		Name:                 "prison",
		Exists:               true,
		HostOnly:             true,
		RequiresHostFirewall: false,
	}
	fake.OnExec = func(_ context.Context, spec isolator.ExecSpec) (int, error) {
		joined := strings.Join(spec.Command, " ")
		switch {
		case joined == "id -u":
			_, _ = fmt.Fprintln(spec.Stdout, "501")
			return 0, nil
		case joined == session.GuestBinary+" ready":
			return 0, nil
		case len(spec.Command) == 3 && spec.Command[0] == "bash":
			snippet := spec.Command[2]
			switch {
			case strings.Contains(snippet, "curl"):
				_, _ = fmt.Fprintln(spec.Stdout, "HTTP/2 200")
				return 0, nil
			case strings.Contains(snippet, "iptables"):
				return 0, nil
			case strings.Contains(snippet, "/.git/"):
				return 1, nil
			case strings.Contains(snippet, "node_modules"):
				return 0, nil
			case strings.HasPrefix(snippet, "touch "):
				return 0, nil
			case strings.HasPrefix(snippet, "test -e '/workspace/"):
				return 0, nil
			case strings.HasPrefix(snippet, "test -e "):
				return 1, nil
			}
		}
		return 1, nil
	}

	current := &session.Session{
		Environment: &session.Environment{
			Overrides: &config.Overrides{Network: "prison"},
			Isolator:  fake,
			HomeDir:   "/Users/host",
		},
		Directory: projectDir,
		Config: &config.Project{
			Box: config.ProjectBox{Shadow: []string{"node_modules"}},
		},
		BoxName: "box-1234567890ab.prison",
	}

	report := Run(context.Background(), current, nil)
	outcomes := make(map[string]Outcome, len(report.Results))
	for _, entry := range report.Results {
		outcomes[entry.Property] = entry.Outcome
	}
	if report.Failures != 2 {
		t.Fatalf("Failures = %d, want 2; results = %+v",
			report.Failures, report.Results)
	}
	wantOutcomes := map[string]Outcome{
		"project mount":   OutcomePass,
		"git hooks":       OutcomePass,
		"git config":      OutcomePass,
		"shadowed paths":  OutcomePass,
		"direct egress":   OutcomeFail,
		"in-box firewall": OutcomeFail,
	}
	for property, want := range wantOutcomes {
		if outcomes[property] != want {
			t.Errorf("%s = %s, want %s", property, outcomes[property], want)
		}
	}
}
