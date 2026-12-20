package vmstore

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"prison/internal/isolator"
	"prison/internal/machine"
)

func TestParseMemoryMiB(t *testing.T) {
	valid := map[string]int{
		"":     2048,
		"512M": 512,
		"512m": 512,
		"8G":   8192,
		"2gb":  2048,
		"1T":   1024 * 1024,
		"1TB":  1024 * 1024,
	}
	for size, want := range valid {
		got, err := ParseMemoryMiB(size, 2048)
		if err != nil || got != want {
			t.Errorf("ParseMemoryMiB(%q) = %d, %v, want %d", size, got, err, want)
		}
	}
	invalid := []string{"G", "M", "B", "GB", "12", "-1G", "0G", "1.5G", "512GM", "10GG", "4MGB"}
	for _, size := range invalid {
		if got, err := ParseMemoryMiB(size, 2048); err == nil {
			t.Errorf("ParseMemoryMiB(%q) = %d, nil error, want error", size, got)
		}
	}
}

func TestReadLogTail(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "console.log")
	if got := ReadLogTail(logPath, 5); got != "" {
		t.Fatalf("missing log = %q, want empty", got)
	}
	if err := os.WriteFile(logPath, []byte("a\nb\nc\nd\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := ReadLogTail(logPath, 2)
	want := ":\n  c\n  d"
	if got != want {
		t.Fatalf("ReadLogTail = %q, want %q", got, want)
	}
}

func TestUnpackGzip(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write([]byte("kernel-image-bytes")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "nested", "Image")
	if err := UnpackGzip(&compressed, target, 0o700, 0o644); err != nil {
		t.Fatalf("UnpackGzip: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "kernel-image-bytes" {
		t.Fatalf("unpacked = %q", got)
	}
	if err := UnpackGzip(strings.NewReader("not-gzip"), target, 0o700, 0o644); err == nil {
		t.Fatal("UnpackGzip(invalid) = nil, want error")
	}
}

func TestBuildBoxDisks(t *testing.T) {
	disks, err := BuildBoxDisks([]isolator.DiskMount{
		{Source: "/state/workspace.ext4", Target: "/workspace/"},
		{Source: "/state/data.ext4", Target: "/data", ReadOnly: true},
	})
	if err != nil {
		t.Fatalf("BuildBoxDisks: %v", err)
	}
	wantDisks := []BoxDisk{
		{Source: "/state/workspace.ext4", Device: "/dev/vdc", Target: "/workspace"},
		{Source: "/state/data.ext4", Device: "/dev/vdd", Target: "/data", ReadOnly: true},
	}
	if !reflect.DeepEqual(disks, wantDisks) {
		t.Fatalf("BuildBoxDisks = %+v, want %+v", disks, wantDisks)
	}
	wantMachine := []machine.Disk{
		{Device: "/dev/vdc", Target: "/workspace"},
		{Device: "/dev/vdd", Target: "/data", ReadOnly: true},
	}
	if got := MachineDisks(disks); !reflect.DeepEqual(got, wantMachine) {
		t.Fatalf("MachineDisks = %+v, want %+v", got, wantMachine)
	}

	invalid := [][]isolator.DiskMount{
		{{Source: "", Target: "/workspace"}},
		{{Source: "workspace.ext4", Target: "/workspace"}},
		{{Source: "/a.ext4", Target: "workspace"}},
		{{Source: "/a.ext4", Target: "/"}},
		{{Source: "/a.ext4", Target: "/workspace"}, {Source: "/a.ext4", Target: "/other"}},
		{{Source: "/a.ext4", Target: "/workspace"}, {Source: "/b.ext4", Target: "/workspace"}},
	}
	for _, mounts := range invalid {
		if got, err := BuildBoxDisks(mounts); err == nil {
			t.Errorf("BuildBoxDisks(%+v) = %+v, nil, want error", mounts, got)
		}
	}
}
