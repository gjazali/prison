package verify

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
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
				rel := strings.TrimSuffix(
					strings.TrimPrefix(snippet, "test -e '/workspace/"), "'")
				if _, err := os.Stat(filepath.Join(projectDir, rel)); err == nil {
					return 0, nil
				}
				return 1, nil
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

func TestRunFailsOnTransportErrors(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	if err := os.MkdirAll(
		filepath.Join(projectDir, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	fake := isolatortest.New()
	fake.Networks["prison"] = isolator.NetworkInfo{
		Name:                 "prison",
		Exists:               true,
		HostOnly:             true,
		RequiresHostFirewall: false,
	}
	fake.OnExec = func(_ context.Context, _ isolator.ExecSpec) (int, error) {
		return 0, errors.New("vsock closed")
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
	for _, property := range []string{
		"git hooks", "git config", "host filesystem", "shadowed paths",
	} {
		if outcomes[property] != OutcomeFail {
			t.Errorf("%s = %s, want FAIL on transport error",
				property, outcomes[property])
		}
	}

	fake.OnExec = func(_ context.Context, spec isolator.ExecSpec) (int, error) {
		if len(spec.Command) == 3 && spec.Command[0] == "bash" &&
			strings.HasPrefix(spec.Command[2], "sudo -n ") {
			return 0, errors.New("vsock closed on sudo")
		}
		return 1, nil
	}
	current.Record = &state.ProjectRecord{
		Box: &state.BoxShape{Sudo: true},
	}
	sudoReport := Run(context.Background(), current, nil)
	sudoOutcomes := make(map[string]Outcome, len(sudoReport.Results))
	for _, entry := range sudoReport.Results {
		sudoOutcomes[entry.Property] = entry.Outcome
	}
	for _, property := range []string{"git hooks", "git config"} {
		if sudoOutcomes[property] != OutcomeFail {
			t.Errorf("%s (sudo) = %s, want FAIL on transport error",
				property, sudoOutcomes[property])
		}
	}
}

func TestRunDetectsShadowLeak(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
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
		if len(spec.Command) == 3 && spec.Command[0] == "bash" {
			snippet := spec.Command[2]
			if strings.HasPrefix(snippet, "touch '/workspace/node_modules/") {
				rel := strings.TrimSuffix(
					strings.TrimPrefix(snippet, "touch '/workspace/"), "'")
				if err := os.WriteFile(
					filepath.Join(projectDir, rel), nil, 0o600); err != nil {
					t.Errorf("WriteFile(%s): %v", rel, err)
				}
				return 0, nil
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
	if outcomes["shadowed paths"] != OutcomeFail {
		t.Fatalf("shadowed paths = %s, want FAIL when marker leaks to host",
			outcomes["shadowed paths"])
	}
	entries, err := os.ReadDir(filepath.Join(projectDir, "node_modules"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("leaked marker was not cleaned up: %v", entries)
	}
}

func TestVerifyMarkerNameIsRandom(t *testing.T) {
	t.Parallel()
	first := verifyMarkerName()
	second := verifyMarkerName()
	if first == second {
		t.Fatalf("verifyMarkerName repeated %q", first)
	}
}

func TestFilterNonLoopbackAddressesIncludesIPv6(t *testing.T) {
	t.Parallel()
	input := []net.Addr{
		&net.IPNet{IP: net.ParseIP("127.0.0.1")},
		&net.IPNet{IP: net.ParseIP("169.254.1.2")},
		&net.IPNet{IP: net.ParseIP("192.168.1.10")},
		&net.IPNet{IP: net.ParseIP("::1")},
		&net.IPNet{IP: net.ParseIP("fe80::1")},
		&net.IPNet{IP: net.ParseIP("ff02::1")},
		&net.IPNet{IP: net.ParseIP("fd00::5")},
		&net.IPNet{IP: net.ParseIP("2001:db8::9")},
	}
	got := filterNonLoopbackAddresses(input)
	want := []string{"192.168.1.10", "fd00::5", "2001:db8::9"}
	if !slices.Equal(got, want) {
		t.Fatalf("filterNonLoopbackAddresses = %v, want %v", got, want)
	}
}
