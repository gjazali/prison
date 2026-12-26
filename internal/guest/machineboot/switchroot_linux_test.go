//go:build linux

package machineboot

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestMaybeSwitchInitramfsRootSkipsWhenNotPID1(t *testing.T) {
	if os.Getpid() == 1 {
		t.Skip("test runs as PID 1")
	}
	if err := MaybeSwitchInitramfsRoot(); err != nil {
		t.Fatalf("MaybeSwitchInitramfsRoot() = %v, want nil", err)
	}
	t.Setenv(switchedRootEnv, "1")
	if err := MaybeSwitchInitramfsRoot(); err != nil {
		t.Fatalf("MaybeSwitchInitramfsRoot(switched) = %v, want nil", err)
	}
}

func TestCopyAndDeleteInitramfsEntry(t *testing.T) {
	srcRoot := t.TempDir()
	dstRoot := t.TempDir()

	var rootStat unix.Stat_t
	if err := unix.Lstat(srcRoot, &rootStat); err != nil {
		t.Fatal(err)
	}
	rootDev := uint64(rootStat.Dev)

	nestedDir := filepath.Join(srcRoot, "etc", "conf.d")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(nestedDir, "run.sh")
	if err := os.WriteFile(filePath, []byte("#!/bin/sh\necho ok\n"), 0o750); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(srcRoot, "etc", "current")
	if err := os.Symlink("conf.d/run.sh", linkPath); err != nil {
		t.Fatal(err)
	}

	srcEtc := filepath.Join(srcRoot, "etc")
	dstEtc := filepath.Join(dstRoot, "etc")
	if err := copyInitramfsEntry(srcEtc, dstEtc, rootDev); err != nil {
		t.Fatalf("copyInitramfsEntry() = %v", err)
	}

	gotBytes, err := os.ReadFile(filepath.Join(dstEtc, "conf.d", "run.sh"))
	if err != nil || string(gotBytes) != "#!/bin/sh\necho ok\n" {
		t.Fatalf("copied file = %q, %v", gotBytes, err)
	}
	info, err := os.Stat(filepath.Join(dstEtc, "conf.d", "run.sh"))
	if err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("copied file mode = %o, %v, want 750", info.Mode().Perm(), err)
	}
	gotLink, err := os.Readlink(filepath.Join(dstEtc, "current"))
	if err != nil || gotLink != "conf.d/run.sh" {
		t.Fatalf("copied symlink = %q, %v, want conf.d/run.sh", gotLink, err)
	}

	// Mismatched rootDev creates an empty mountpoint directory and skips files.
	mountPointDst := filepath.Join(dstRoot, "other-dev-dir")
	if err := copyInitramfsEntry(srcEtc, mountPointDst, rootDev+1); err != nil {
		t.Fatalf("copyInitramfsEntry(other dev dir) = %v", err)
	}
	entries, err := os.ReadDir(mountPointDst)
	if err != nil || len(entries) != 0 {
		t.Fatalf("other-dev dir entries = %v, %v, want empty mountpoint",
			entries, err)
	}
	skippedFileDst := filepath.Join(dstRoot, "skipped-file")
	if err := copyInitramfsEntry(filePath, skippedFileDst, rootDev+1); err != nil {
		t.Fatalf("copyInitramfsEntry(other dev file) = %v", err)
	}
	if _, err := os.Stat(skippedFileDst); !os.IsNotExist(err) {
		t.Fatalf("other-dev file was copied unexpectedly: %v", err)
	}

	// deleteInitramfsEntry skips entries on a different device.
	deleteInitramfsEntry(srcEtc, rootDev+1)
	if _, err := os.Stat(filePath); err != nil {
		t.Fatalf("file deleted despite mismatched device: %v", err)
	}

	// deleteInitramfsEntry removes entries on the matching device.
	deleteInitramfsEntry(srcEtc, rootDev)
	if _, err := os.Stat(srcEtc); !os.IsNotExist(err) {
		t.Fatalf("srcEtc survived deleteInitramfsEntry: %v", err)
	}
}
