package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/broker/control"
	"prison/internal/isolator"
	"prison/internal/state"
)

func TestDoctorEnvironmentNamesKeepsNamesOnly(t *testing.T) {
	t.Parallel()
	names := doctorEnvironmentNames([]string{
		"PATH=/usr/bin",
		"PRISON_ROOT=/Users/you/.prison",
		"HOME=/Users/you",
		"PRISON_DOMAIN=cells",
		"PRISONER=not ours",
	})
	want := []string{"PRISON_DOMAIN", "PRISON_ROOT"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("doctorEnvironmentNames = %v, want %v", names, want)
	}
	for _, name := range names {
		if strings.ContainsAny(name, "=/") {
			t.Errorf("doctorEnvironmentNames name = %q, want no value", name)
		}
	}
}

func TestDoctorShortenHomeRewritesOnlyTheHomePrefix(t *testing.T) {
	t.Parallel()
	cases := []struct{ path, home, want string }{
		{"/Users/you/.prison", "/Users/you", "~/.prison"},
		{"/Users/you", "/Users/you", "~"},
		{"/tmp/prison", "/Users/you", "/tmp/prison"},
		{"/Users/younger/.prison", "/Users/you", "/Users/younger/.prison"},
		{"/tmp/prison", "", "/tmp/prison"},
	}
	for _, testCase := range cases {
		got := doctorShortenHome(testCase.path, testCase.home)
		if got != testCase.want {
			t.Errorf("doctorShortenHome(%q, %q) = %q, want %q",
				testCase.path, testCase.home, got, testCase.want)
		}
	}
}

func TestDescribeListenerReportsBoundState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		listener control.Listener
		want     string
	}{
		{
			listener: control.Listener{
				Address: "192.168.64.1", Port: 8787, Bound: true},
			want: "192.168.64.1:8787, bound",
		},
		{
			listener: control.Listener{
				Address: "192.168.64.1", Error: "address in use"},
			want: "192.168.64.1, not bound: address in use",
		},
		{
			listener: control.Listener{Address: "192.168.64.1"},
			want:     "192.168.64.1, not bound",
		},
	}
	for _, testCase := range cases {
		if got := describeListener(testCase.listener); got != testCase.want {
			t.Errorf("describeListener = %q, want %q", got, testCase.want)
		}
	}
}

func TestRenderDoctorSectionsFormatsMainAndTitledSections(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	renderDoctorSections(&out, []isolator.DoctorSection{
		{
			Entries: []isolator.DoctorEntry{
				{Label: "prison-vz", Value: "/usr/local/bin/prison-vz (ok)"},
				{Label: "kernel", Value: "embedded"},
			},
		},
		{
			Title: "disk usage",
			Entries: []isolator.DoctorEntry{
				{Label: "images", Value: "12 MiB (2 stored)"},
				{Label: "boxes", Value: "0 B (0 present)"},
			},
		},
	})
	want := "    prison-vz    /usr/local/bin/prison-vz (ok)\n" +
		"    kernel       embedded\n" +
		"\n" +
		"    disk usage\n" +
		"      images     12 MiB (2 stored)\n" +
		"      boxes      0 B (0 present)\n"
	if out.String() != want {
		t.Errorf("renderDoctorSections =\n%q\nwant\n%q", out.String(), want)
	}
}

func TestDoctorProjectPathTextHandlesHostlessAndErrors(t *testing.T) {
	t.Parallel()
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	withSource, err := root.NewHostlessProject("repo")
	if err != nil {
		t.Fatal(err)
	}
	if err := withSource.SaveRecord(&state.ProjectRecord{
		Slug:          "repo",
		Source:        "https://github.com/example/repo",
		WorkspaceMode: state.WorkspaceModeHostless,
	}); err != nil {
		t.Fatal(err)
	}
	if got := doctorProjectPathText(withSource); got != "https://github.com/example/repo" {
		t.Errorf("doctorProjectPathText(hostless source) = %q", got)
	}

	emptyBox, err := root.NewHostlessProject("scratch")
	if err != nil {
		t.Fatal(err)
	}
	if err := emptyBox.SaveRecord(&state.ProjectRecord{
		Slug:          "scratch",
		WorkspaceMode: state.WorkspaceModeHostless,
	}); err != nil {
		t.Fatal(err)
	}
	if got := doctorProjectPathText(emptyBox); got != "(empty workspace)" {
		t.Errorf("doctorProjectPathText(hostless empty) = %q, want (empty workspace)", got)
	}

	corrupt, err := root.NewHostlessProject("broken")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corrupt.RecordFile(), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := doctorProjectPathText(corrupt); !strings.Contains(got, "cannot read the record:") {
		t.Errorf("doctorProjectPathText(corrupt) = %q, want record error", got)
	}

	hostDir := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hostProject, err := root.Project(hostDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := doctorProjectPathText(hostProject); got != "path unknown, no project.json" {
		t.Errorf("doctorProjectPathText(no record) = %q", got)
	}
	if err := hostProject.SaveRecord(&state.ProjectRecord{Path: hostDir}); err != nil {
		t.Fatal(err)
	}
	if got := doctorProjectPathText(hostProject); got != hostDir {
		t.Errorf("doctorProjectPathText(present) = %q, want %q", got, hostDir)
	}
	if err := os.RemoveAll(hostDir); err != nil {
		t.Fatal(err)
	}
	if got := doctorProjectPathText(hostProject); got != hostDir+" (missing)" {
		t.Errorf("doctorProjectPathText(missing) = %q, want %q", got, hostDir+" (missing)")
	}
}
