package hostfw

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
)

type recordingRunner struct {
	commands []string
	replies  map[string]string
	failures map[string]bool
}

func (runner *recordingRunner) run(ctx context.Context, name string, args ...string) (string, error) {
	command := strings.TrimSpace(name + " " + strings.Join(args, " "))
	runner.commands = append(runner.commands, command)
	if runner.failures[command] {
		return runner.replies[command], os.ErrPermission
	}
	return runner.replies[command], nil
}

func newRecordingRunner() *recordingRunner {
	return &recordingRunner{
		replies:  map[string]string{},
		failures: map[string]bool{},
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("cannot write %s: %v", path, err)
	}
}

func checkCommands(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("ran %d commands, want %d\ngot:  %s\nwant: %s",
			len(got), len(want), strings.Join(got, "\n      "),
			strings.Join(want, "\n      "))
	}
	for index := range want {
		if got[index] != want[index] {
			t.Errorf("command %d = %q, want %q", index, got[index], want[index])
		}
	}
}

var ipv4Spec = Spec{SubnetV4: "192.168.64.0/24", BrokerPort: 8787}

func TestSpecValidation(t *testing.T) {
	cases := []struct {
		name  string
		spec  Spec
		fails bool
	}{
		{name: "good", spec: ipv4Spec},
		{name: "unmasked ipv4", spec: Spec{SubnetV4: "192.168.64.5/24", BrokerPort: 8787}},
		{name: "no subnet", spec: Spec{BrokerPort: 8787}, fails: true},
		{name: "invalid subnet", spec: Spec{SubnetV4: "not-a-cidr", BrokerPort: 8787}, fails: true},
		{name: "ipv6 subnet", spec: Spec{SubnetV4: "2001:db8::/64", BrokerPort: 8787}, fails: true},
		{name: "default route subnet", spec: Spec{SubnetV4: "0.0.0.0/0", BrokerPort: 8787}, fails: true},
		{name: "injected nft syntax", spec: Spec{SubnetV4: "10.0.0.0/24; drop", BrokerPort: 8787}, fails: true},
		{name: "port zero", spec: Spec{SubnetV4: "10.0.0.0/24"}, fails: true},
		{
			name:  "port too high",
			spec:  Spec{SubnetV4: "10.0.0.0/24", BrokerPort: 70000},
			fails: true,
		},
	}
	for _, testCase := range cases {
		err := testCase.spec.validate()
		if testCase.fails && err == nil {
			t.Errorf("%s: validate() = nil, want an error", testCase.name)
		}
		if !testCase.fails && err != nil {
			t.Errorf("%s: validate() = %v, want nil", testCase.name, err)
		}
	}
	canonical := nftRules(Spec{SubnetV4: "192.168.64.5/24", BrokerPort: 8787})
	if !strings.Contains(canonical, "ip saddr 192.168.64.0/24 drop") {
		t.Errorf("nftRules did not canonicalize subnet:\n%s", canonical)
	}
}

func TestNonLinuxHostFirewallIsUnsupported(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("linux supports nftables hostfw")
	}
	state, err := Status(context.Background(), ipv4Spec, newRecordingRunner().run)
	if err != nil || state != StateUnsupported {
		t.Fatalf("Status on %s = (%q, %v), want (%q, nil)",
			runtime.GOOS, state, err, StateUnsupported)
	}
	if err := Install(context.Background(), ipv4Spec, t.TempDir(), newRecordingRunner().run); err == nil {
		t.Errorf("Install on %s = nil, want unsupported error", runtime.GOOS)
	}
	if err := Remove(context.Background(), newRecordingRunner().run); err == nil {
		t.Errorf("Remove on %s = nil, want unsupported error", runtime.GOOS)
	}
}

func TestFormatPorts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ports []int
		want  string
	}{
		{nil, "no ports"},
		{[]int{8787}, "port 8787"},
		{[]int{8787, 2049}, "ports 8787 and 2049"},
		{[]int{80, 443, 8787}, "ports 80, 443 and 8787"},
	}
	for _, tc := range cases {
		if got := FormatPorts(tc.ports); got != tc.want {
			t.Errorf("FormatPorts(%v) = %q, want %q", tc.ports, got, tc.want)
		}
	}
}
