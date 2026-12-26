package guest

import (
	"reflect"
	"strings"
	"testing"

	"prison/internal/guest/procrun"
)

func TestReadInitConfiguration(t *testing.T) {
	environment := func(values map[string]string) func(string) (string, bool) {
		return func(name string) (string, bool) {
			value, ok := values[name]
			return value, ok
		}
	}
	got, err := readInitConfiguration([]string{"sleep", "infinity"},
		environment(map[string]string{"PRISON_TOKEN": "t"}))
	if err != nil {
		t.Fatal(err)
	}
	want := initConfiguration{token: "t", brokerPort: 8787,
		command: []string{"sleep", "infinity"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("readInitConfiguration() = %+v, want %+v", got, want)
	}
	got, err = readInitConfiguration([]string{"bash"},
		environment(map[string]string{"PRISON_TOKEN": "t",
			"PRISON_BROKER_PORT": "18787", "PRISON_SUDO": "yes",
			"PRISON_PERSIST_PATHS":   "/home/dev:/workspace/.venv:",
			"PRISON_READ_ONLY_FILES": "/workspace/.git/config"}))
	if err != nil || got.brokerPort != 18787 || !got.sudo ||
		!reflect.DeepEqual(got.persistPaths,
			[]string{"/home/dev", "/workspace/.venv"}) ||
		!reflect.DeepEqual(got.readOnlyFiles,
			[]string{"/workspace/.git/config"}) {
		t.Fatalf("readInitConfiguration(overrides) = %+v, %v, want port "+
			"18787, sudo, two paths, and one read-only file", got, err)
	}
	if _, err := readInitConfiguration(nil,
		environment(map[string]string{"PRISON_TOKEN": "t"})); err == nil {
		t.Fatal("readInitConfiguration(nil) = nil, want an error")
	}
	if _, err := readInitConfiguration([]string{"sh"},
		environment(map[string]string{})); err == nil {
		t.Fatal("readInitConfiguration(no token) = nil, want an error")
	}
	if _, err := readInitConfiguration([]string{"sh"},
		environment(map[string]string{"PRISON_TOKEN": "t",
			"PRISON_BROKER_PORT": "http"})); err == nil {
		t.Fatal("readInitConfiguration(bad port) = nil, want an error")
	}
}

func TestChildEnvironment(t *testing.T) {
	got := childEnvironment([]string{"PATH=/bin", "PRISON_TOKEN=secret",
		"HOME=/root", "PRISON_SUDO=yes", "TERM=xterm"},
		procrun.Identity{UID: 501, GID: 501, Home: "/home/dev"})
	want := []string{"PATH=/bin", "PRISON_SUDO=yes", "TERM=xterm",
		"HOME=/home/dev", "USER=dev", "LOGNAME=dev"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("childEnvironment() = %q, want %q", got, want)
	}
	for _, entry := range got {
		if strings.Contains(entry, "secret") {
			t.Fatalf("childEnvironment() entry = %q, want no token", entry)
		}
	}
}

func TestParentsUnderHome(t *testing.T) {
	cases := []struct {
		path string
		want []string
	}{
		{"/home/dev/.claude", nil},
		{"/home/dev/.local/share/opencode",
			[]string{"/home/dev/.local/share", "/home/dev/.local"}},
		{"/home/devil/.cache/tool", nil},
	}
	for _, c := range cases {
		got := parentsUnderHome("/home/dev", c.path)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("parentsUnderHome(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}
