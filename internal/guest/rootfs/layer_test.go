package rootfs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestCleanOCITarPath(t *testing.T) {
	cases := []struct {
		raw    string
		want   string
		wantOK bool
	}{
		{"", ".", true},
		{".", ".", true},
		{"./", ".", true},
		{"/", ".", true},
		{"./etc/passwd", "etc/passwd", true},
		{"/etc/passwd", "etc/passwd", true},
		{"etc/sub/../passwd", "etc/passwd", true},
		{" leading/trailing ", " leading/trailing ", true},
		{"..", "", false},
		{"../etc/shadow", "", false},
		{"/../etc/shadow", "", false},
		{"./../etc/shadow", "", false},
		{"a/../../etc/shadow", "", false},
		{"etc/pass\x00wd", "", false},
	}
	for _, tc := range cases {
		got, ok := cleanOCITarPath(tc.raw)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("cleanOCITarPath(%q) = (%q, %v), want (%q, %v)",
				tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestApplyWhiteout(t *testing.T) {
	outer := t.TempDir()
	sentinel := filepath.Join(outer, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(outer, "sub")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(parent, "file.txt")
	other := filepath.Join(parent, "other.txt")
	if err := os.WriteFile(child, []byte("child"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}

	if handled, err := applyWhiteout(parent, "normal.txt"); handled || err != nil {
		t.Fatalf("applyWhiteout(normal) = (%v, %v), want (false, nil)",
			handled, err)
	}

	for _, bad := range []string{".wh.", ".wh..", ".wh...", ".wh.a/b"} {
		handled, err := applyWhiteout(parent, bad)
		if !handled || err == nil {
			t.Errorf("applyWhiteout(%q) = (%v, %v), want (true, error)",
				bad, handled, err)
		}
		if _, statErr := os.Stat(child); statErr != nil {
			t.Fatalf("after %q, child removed: %v", bad, statErr)
		}
		if _, statErr := os.Stat(sentinel); statErr != nil {
			t.Fatalf("after %q, outer sentinel removed: %v", bad, statErr)
		}
	}

	handled, err := applyWhiteout(parent, ".wh.file.txt")
	if !handled || err != nil {
		t.Fatalf("applyWhiteout(.wh.file.txt) = (%v, %v), want (true, nil)",
			handled, err)
	}
	if _, err := os.Stat(child); !os.IsNotExist(err) {
		t.Fatalf("child still exists after valid whiteout: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("sibling file removed by targeted whiteout: %v", err)
	}

	handled, err = applyWhiteout(parent, whiteoutOpaque)
	if !handled || err != nil {
		t.Fatalf("applyWhiteout(opaque) = (%v, %v), want (true, nil)",
			handled, err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 0 {
		t.Fatalf("entries after opaque whiteout = %v, %v, want empty",
			entries, err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("outer sentinel removed by opaque whiteout: %v", err)
	}
}

func TestResolveDirInRootAndSymlinks(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "usr", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "var"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("usr/bin", filepath.Join(root, "bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/run", filepath.Join(root, "var", "run")); err != nil {
		t.Fatal(err)
	}

	gotBin, err := resolveDirInRoot(root, "bin/tools")
	if err != nil {
		t.Fatalf("resolveDirInRoot(bin/tools) = %v", err)
	}
	wantBin := filepath.Join(root, "usr", "bin", "tools")
	if gotBin != wantBin {
		t.Fatalf("resolveDirInRoot(bin/tools) = %q, want %q", gotBin, wantBin)
	}

	gotRun, err := resolveDirInRoot(root, "var/run/lock")
	if err != nil {
		t.Fatalf("resolveDirInRoot(var/run/lock) = %v", err)
	}
	wantRun := filepath.Join(root, "run", "lock")
	if gotRun != wantRun {
		t.Fatalf("resolveDirInRoot(var/run/lock) = %q, want %q", gotRun, wantRun)
	}

	resolved, ok := resolveExistingSymlinkDir(root, filepath.Join(root, "bin"))
	if !ok || resolved != filepath.Join(root, "usr", "bin") {
		t.Fatalf("resolveExistingSymlinkDir(bin) = %q, %v", resolved, ok)
	}

	// Symlink pointing outside with `..` stays clamped to root.
	if err := os.Symlink("../../../../etc", filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	clamped, err := resolveDirInRoot(root, "escape")
	if err != nil || clamped != filepath.Join(root, "etc") {
		t.Fatalf("resolveDirInRoot(escape) = %q, %v, want %q",
			clamped, err, filepath.Join(root, "etc"))
	}

	// Symlink loops return an error.
	if err := os.Symlink("b", filepath.Join(root, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(root, "b")); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveDirInRoot(root, "a/sub"); err == nil {
		t.Fatal("resolveDirInRoot(loop) = nil error, want error")
	}
}

func TestResolveExistingDirAndSymlinkAreReadOnly(t *testing.T) {
	root := t.TempDir()
	regular := filepath.Join(root, "regular.txt")
	if err := os.WriteFile(regular, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing/sub", filepath.Join(root, "broken")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("regular.txt", filepath.Join(root, "filelink")); err != nil {
		t.Fatal(err)
	}

	if got, ok := resolveExistingSymlinkDir(root, filepath.Join(root, "broken")); ok {
		t.Fatalf("resolveExistingSymlinkDir(broken) = %q, true, want false", got)
	}
	if _, err := os.Lstat(filepath.Join(root, "missing")); !os.IsNotExist(err) {
		t.Fatalf("resolveExistingSymlinkDir created missing target: %v", err)
	}

	if got, ok := resolveExistingSymlinkDir(root, filepath.Join(root, "filelink")); ok {
		t.Fatalf("resolveExistingSymlinkDir(filelink) = %q, true, want false", got)
	}
	gotContent, err := os.ReadFile(regular)
	if err != nil || string(gotContent) != "keep" {
		t.Fatalf("regular.txt altered by resolveExistingSymlinkDir: %q, %v",
			gotContent, err)
	}

	if _, err := resolveExistingDirInRoot(root, "missing/dir"); err == nil {
		t.Fatal("resolveExistingDirInRoot(missing/dir) = nil, want error")
	}
	if _, err := os.Lstat(filepath.Join(root, "missing")); !os.IsNotExist(err) {
		t.Fatalf("resolveExistingDirInRoot created missing dir: %v", err)
	}

	if _, err := resolveExistingDirInRoot(root, "regular.txt/sub"); err == nil {
		t.Fatal("resolveExistingDirInRoot(regular.txt/sub) = nil, want error")
	}
	gotContent, err = os.ReadFile(regular)
	if err != nil || string(gotContent) != "keep" {
		t.Fatalf("regular.txt altered by resolveExistingDirInRoot: %q, %v",
			gotContent, err)
	}
}

func TestOpenLayerTarStreamAndXattrs(t *testing.T) {
	dir := t.TempDir()
	rawPath := filepath.Join(dir, "raw.tar")
	if err := os.WriteFile(rawPath, []byte("plain tar data"), 0o644); err != nil {
		t.Fatal(err)
	}
	rawFile, err := os.Open(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawFile.Close()
	reader, closeRaw, err := openLayerTarStream(rawFile)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	closeRaw()
	if err != nil || string(data) != "plain tar data" {
		t.Fatalf("raw stream = %q, %v", data, err)
	}

	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write([]byte("gzipped tar data"))
	_ = gzw.Close()
	gzPath := filepath.Join(dir, "layer.tar.gz")
	if err := os.WriteFile(gzPath, gzBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	gzFile, err := os.Open(gzPath)
	if err != nil {
		t.Fatal(err)
	}
	defer gzFile.Close()
	gzReader, closeGZ, err := openLayerTarStream(gzFile)
	if err != nil {
		t.Fatal(err)
	}
	gzData, err := io.ReadAll(gzReader)
	closeGZ()
	if err != nil || string(gzData) != "gzipped tar data" {
		t.Fatalf("gzip stream = %q, %v", gzData, err)
	}

	xattrs := extractTarXattrs(&tar.Header{
		PAXRecords: map[string]string{
			"SCHILY.xattr.security.capability": "cap",
			"SCHILY.xattr.":                    "ignored",
			"mtime":                            "123",
		},
	})
	if len(xattrs) != 1 || string(xattrs["security.capability"]) != "cap" {
		t.Fatalf("extractTarXattrs() = %v, want single capability entry", xattrs)
	}
}
