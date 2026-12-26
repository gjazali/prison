//go:build linux

package machineboot

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/guest/procrun"
	"prison/internal/machine"
)

func TestMountDisksValidationAndSafety(t *testing.T) {
	logger := log.New(io.Discard, "", 0)
	runner := &procrun.Runner{}

	mounted, err := mountDisks(nil, runner, logger)
	if err != nil || len(mounted) != 0 {
		t.Fatalf("mountDisks(nil) = %v, %v, want nil, nil", mounted, err)
	}

	dir := t.TempDir()
	blankDevice := filepath.Join(dir, "blank.img")
	if err := os.WriteFile(blankDevice, make([]byte, diskProbeBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	foreignHeader := make([]byte, diskProbeBytes)
	foreignHeader[0] = 0x42
	foreignDevice := filepath.Join(dir, "foreign.img")
	if err := os.WriteFile(foreignDevice, foreignHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	shortDevice := filepath.Join(dir, "short.img")
	if err := os.WriteFile(shortDevice, make([]byte, 128), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		disk    machine.Disk
		wantErr string
	}{
		{
			name:    "empty device",
			disk:    machine.Disk{Target: "/mnt/data"},
			wantErr: "no device path",
		},
		{
			name:    "relative target",
			disk:    machine.Disk{Device: blankDevice, Target: "mnt/data"},
			wantErr: "is not valid",
		},
		{
			name:    "root target",
			disk:    machine.Disk{Device: blankDevice, Target: "/"},
			wantErr: "is not valid",
		},
		{
			name:    "missing device",
			disk:    machine.Disk{Device: filepath.Join(dir, "missing"), Target: "/mnt/data"},
			wantErr: "cannot open",
		},
		{
			name:    "short device",
			disk:    machine.Disk{Device: shortDevice, Target: "/mnt/data"},
			wantErr: "cannot read",
		},
		{
			name:    "blank read-only disk",
			disk:    machine.Disk{Device: blankDevice, Target: filepath.Join(dir, "mnt1"), ReadOnly: true},
			wantErr: "cannot be mounted read-only",
		},
		{
			name:    "unrecognized data",
			disk:    machine.Disk{Device: foreignDevice, Target: filepath.Join(dir, "mnt2")},
			wantErr: "unrecognized data",
		},
	}

	dev := procrun.Identity{Name: "dev", UID: 501, GID: 501, Home: "/home/dev"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := mountOneDisk(tc.disk, dev, runner, logger)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("mountOneDisk() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestProbeDiskDeviceAndTrimMount(t *testing.T) {
	dir := t.TempDir()
	device := filepath.Join(dir, "ext4.img")
	wantHeader := makeExt4Header(2, 1024, 0)
	if err := os.WriteFile(device, wantHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	header, _, sizeErr, err := probeDiskDevice(device)
	if err != nil {
		t.Fatalf("probeDiskDevice() err = %v", err)
	}
	if sizeErr == nil {
		t.Fatal("probeDiskDevice(regular file) sizeErr = nil, want ioctl error")
	}
	if classifyDiskHeader(header) != diskExt4 {
		t.Fatalf("classifyDiskHeader(probed) = %v, want diskExt4",
			classifyDiskHeader(header))
	}

	// Missing directory returns without panicking.
	trimMount(filepath.Join(dir, "missing"))
}

func TestHasOtherUserProcessesIn(t *testing.T) {
	procDir := t.TempDir()
	writeCmdline := func(name, content string) {
		p := filepath.Join(procDir, name)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "cmdline"),
			[]byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeCmdline("1", "prison-guest\x00init\x00")
	writeCmdline("2", "")
	if err := os.MkdirAll(filepath.Join(procDir, "self"), 0o755); err != nil {
		t.Fatal(err)
	}

	if hasOtherUserProcessesIn(procDir, 1) {
		t.Fatal("hasOtherUserProcessesIn(only PID 1 and kernel thread) = true, want false")
	}

	writeCmdline("42", "sleep\x00infinity\x00")
	if !hasOtherUserProcessesIn(procDir, 1) {
		t.Fatal("hasOtherUserProcessesIn(with PID 42) = false, want true")
	}
}
