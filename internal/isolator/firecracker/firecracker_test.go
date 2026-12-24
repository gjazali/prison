package firecracker

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func testDriver(binaryFound, deviceUsable bool) *Driver {
	driver := New(Options{})
	driver.lookPath = func(file string) (string, error) {
		if !binaryFound {
			return "", errors.New("not found")
		}
		return "/usr/local/bin/" + file, nil
	}
	driver.deviceIsUsable = func(string) bool { return deviceUsable }
	driver.runVersionCheck = func(context.Context, string) (string, error) {
		return "Firecracker v1.17.0", nil
	}
	driver.getenv = func(string) string { return "" }
	driver.fileExists = func(string) bool { return false }
	return driver
}

func TestRequire(t *testing.T) {
	cases := []struct {
		name         string
		binaryFound  bool
		deviceUsable bool
		wantMessage  string
	}{
		{"ready", true, true, ""},
		{"no binary", false, true, "`firecracker` not found"},
		{"no kvm", true, false, "cannot use /dev/kvm"},
	}
	for _, c := range cases {
		driver := testDriver(c.binaryFound, c.deviceUsable)
		err := driver.Require(context.Background())
		if c.wantMessage == "" {
			if err != nil {
				t.Errorf("%s: Require = %v, want nil", c.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.wantMessage) {
			t.Errorf("%s: Require = %v, want %q", c.name, err, c.wantMessage)
		}
	}
}

func TestDoctorReportsVersionAndDevice(t *testing.T) {
	sections := testDriver(true, false).Doctor(context.Background())
	if len(sections) != 1 {
		t.Fatalf("len(sections) = %d, want 1", len(sections))
	}
	entries := map[string]string{}
	for _, entry := range sections[0].Entries {
		entries[entry.Label] = entry.Value
	}
	wants := map[string]string{
		"firecracker": "Firecracker v1.17.0",
		"kvm":         "/dev/kvm not usable",
		"buildkit":    "no BuildKit daemon found",
		"kernel":      "missing",
		"nfs server":  "installed",
		"nfs helper":  "missing",
	}
	for label, want := range wants {
		if !strings.Contains(entries[label], want) {
			t.Errorf("Doctor[%q] = %q, want %q", label, entries[label], want)
		}
	}
}
