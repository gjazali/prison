package cli

import (
	"strings"
	"testing"

	"prison/internal/broker/control"
	"prison/internal/isolator"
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
