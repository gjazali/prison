package guest

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testTarEntry struct {
	name     string
	typeflag byte
	body     string
	linkname string
	mode     int64
	modTime  time.Time
}

type testZipEntry struct {
	name string
	body string
	mode fs.FileMode
}

func buildTarBytes(t *testing.T, entries []testTarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := tar.NewWriter(&buf)
	for _, entry := range entries {
		typeflag := entry.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		mode := entry.mode
		if mode == 0 {
			if typeflag == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		header := &tar.Header{
			Name:     entry.name,
			Typeflag: typeflag,
			Mode:     mode,
			Linkname: entry.linkname,
			ModTime:  entry.modTime,
		}
		if typeflag == tar.TypeReg || typeflag == tar.TypeRegA {
			header.Size = int64(len(entry.body))
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatalf("WriteHeader(%q) = %v", entry.name, err)
		}
		if typeflag == tar.TypeReg || typeflag == tar.TypeRegA {
			if _, err := writer.Write([]byte(entry.body)); err != nil {
				t.Fatalf("Write(%q) = %v", entry.name, err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("tar.Writer.Close() = %v", err)
	}
	return buf.Bytes()
}

func buildGzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write(data); err != nil {
		t.Fatalf("gzip.Write() = %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("gzip.Close() = %v", err)
	}
	return buf.Bytes()
}

func compressWithCommand(t *testing.T, name string, args []string,
	data []byte) []byte {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s is not installed", name)
	}
	cmd := exec.Command(name, args...)
	cmd.Stdin = bytes.NewReader(data)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %v failed: %v (%s)", name, args, err, stderr.String())
	}
	return out.Bytes()
}

func buildZipBytes(t *testing.T, entries []testZipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, entry := range entries {
		header := &zip.FileHeader{
			Name:   entry.name,
			Method: zip.Deflate,
		}
		if entry.mode != 0 {
			header.SetMode(entry.mode)
		}
		w, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatalf("zip.CreateHeader(%q) = %v", entry.name, err)
		}
		if !strings.HasSuffix(entry.name, "/") {
			if _, err := w.Write([]byte(entry.body)); err != nil {
				t.Fatalf("zip.Write(%q) = %v", entry.name, err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("zip.Writer.Close() = %v", err)
	}
	return buf.Bytes()
}

func assertNoIngestTempEntries(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir(%s) = %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".prison-ingest-") {
			t.Fatalf("unexpected temporary entry %q left in %s",
				entry.Name(), dir)
		}
	}
}

func makeDirTreeWritableForCleanup(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
}

func TestIngestPlainFileAndNoExtract(t *testing.T) {
	t.Run("plain script", func(t *testing.T) {
		dest := t.TempDir()
		body := "#!/bin/sh\necho hello\n"
		report, err := ingest(strings.NewReader(body), ingestOptions{
			Dir:      dest,
			Filename: "/tmp/sub/install.sh",
		})
		if err != nil {
			t.Fatalf("ingest() = %v", err)
		}
		if report.Format != "file" || report.Entries != 1 ||
			report.Bytes != int64(len(body)) {
			t.Fatalf("report = %+v", report)
		}
		got, err := os.ReadFile(filepath.Join(dest, "install.sh"))
		if err != nil || string(got) != body {
			t.Fatalf("ReadFile() = %q, %v; want %q", got, err, body)
		}
		assertNoIngestTempEntries(t, dest)
	})

	t.Run("no-extract keeps tar.gz verbatim", func(t *testing.T) {
		dest := t.TempDir()
		payload := buildGzipBytes(t, buildTarBytes(t, []testTarEntry{
			{name: "pkg/a.txt", body: "hello"},
		}))
		report, err := ingest(bytes.NewReader(payload), ingestOptions{
			Dir:       dest,
			Filename:  "release.tar.gz",
			NoExtract: true,
		})
		if err != nil {
			t.Fatalf("ingest() = %v", err)
		}
		if report.Format != "file" || report.Bytes != int64(len(payload)) {
			t.Fatalf("report = %+v", report)
		}
		got, err := os.ReadFile(filepath.Join(dest, "release.tar.gz"))
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("saved archive mismatch: err=%v len=%d", err, len(got))
		}
		assertNoIngestTempEntries(t, dest)
	})

	t.Run("filename sanitization", func(t *testing.T) {
		cases := map[string]string{
			"":                  "download",
			".":                 "download",
			"..":                "download",
			"../../etc/passwd":  "passwd",
			`..\..\evil.sh`:     "evil.sh",
			"dir/..":            "download",
			"bad\x00name\n.txt": "badname.txt",
			"   ":               "download",
			"plain-tool.tar.gz": "plain-tool.tar.gz",
		}
		for input, want := range cases {
			if got := sanitizeFilename(input); got != want {
				t.Errorf("sanitizeFilename(%q) = %q, want %q", input, got, want)
			}
		}
	})

	t.Run("rejects existing destination", func(t *testing.T) {
		dest := t.TempDir()
		if err := os.WriteFile(filepath.Join(dest, "script.sh"),
			[]byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := ingest(strings.NewReader("new"), ingestOptions{
			Dir:      dest,
			Filename: "script.sh",
		})
		if err == nil {
			t.Fatal("ingest() succeeded over existing file, want error")
		}
		got, _ := os.ReadFile(filepath.Join(dest, "script.sh"))
		if string(got) != "old" {
			t.Fatalf("existing file changed to %q", got)
		}
		assertNoIngestTempEntries(t, dest)
	})
}

func TestIngestTarFeaturesAndModes(t *testing.T) {
	dest := t.TempDir()
	makeDirTreeWritableForCleanup(t, dest)

	modTime := time.Date(2025, 4, 5, 6, 7, 8, 0, time.UTC)
	archive := buildTarBytes(t, []testTarEntry{
		{name: ".", typeflag: tar.TypeDir, mode: 0o555},
		{name: "./readonly", typeflag: tar.TypeDir, mode: 0o555,
			modTime: modTime},
		{name: "./readonly/file.txt", body: "immutable", mode: 0o444,
			modTime: modTime},
		{name: "bin/tool", body: "elf", mode: 0o4755},
		{name: "bin/link", typeflag: tar.TypeSymlink, linkname: "tool"},
		{name: "bin/hard", typeflag: tar.TypeLink, linkname: "bin/tool"},
	})

	report, err := ingest(bytes.NewReader(archive), ingestOptions{
		Dir:      dest,
		Filename: "bundle.tar",
	})
	if err != nil {
		t.Fatalf("ingest() = %v", err)
	}
	if report.Format != "tar" || report.Unwrapped {
		t.Fatalf("report = %+v", report)
	}

	got, err := os.ReadFile(filepath.Join(dest, "readonly/file.txt"))
	if err != nil || string(got) != "immutable" {
		t.Fatalf("readonly/file.txt = %q, %v", got, err)
	}
	dirInfo, err := os.Stat(filepath.Join(dest, "readonly"))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o555 {
		t.Fatalf("readonly dir mode = %o, want 555", dirInfo.Mode().Perm())
	}
	toolInfo, err := os.Stat(filepath.Join(dest, "bin/tool"))
	if err != nil {
		t.Fatal(err)
	}
	if toolInfo.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
		t.Fatalf("special bits not stripped: %v", toolInfo.Mode())
	}
	if toolInfo.Mode().Perm() != 0o755 {
		t.Fatalf("bin/tool perm = %o, want 755", toolInfo.Mode().Perm())
	}
	target, err := os.Readlink(filepath.Join(dest, "bin/link"))
	if err != nil || target != "tool" {
		t.Fatalf("Readlink(bin/link) = %q, %v", target, err)
	}
	hardInfo, err := os.Stat(filepath.Join(dest, "bin/hard"))
	if err != nil || !os.SameFile(toolInfo, hardInfo) {
		t.Fatalf("bin/hard is not hardlinked to bin/tool: err=%v", err)
	}
	assertNoIngestTempEntries(t, dest)
}

func TestIngestEmptyTar(t *testing.T) {
	dest := t.TempDir()
	emptyTar := buildTarBytes(t, nil)
	report, err := ingest(bytes.NewReader(emptyTar), ingestOptions{
		Dir:      dest,
		Filename: "workspace.tar",
	})
	if err != nil {
		t.Fatalf("ingest(empty tar) = %v", err)
	}
	if report.Format != "tar" || report.Entries != 0 {
		t.Fatalf("report = %+v, want tar with 0 entries", report)
	}
	entries, err := os.ReadDir(dest)
	if err != nil || len(entries) != 0 {
		t.Fatalf("dest entries = %v, %v; want empty", entries, err)
	}
}

func TestIngestCompressedTarFormats(t *testing.T) {
	rawTar := buildTarBytes(t, []testTarEntry{
		{name: "proj/README.md", body: "hello world"},
		{name: "proj/sub/code.go", body: "package main\n"},
	})

	cases := []struct {
		name       string
		filename   string
		wantFormat string
		makeData   func(t *testing.T) []byte
	}{
		{
			name:       "tar.gz by extension",
			filename:   "proj.tar.gz",
			wantFormat: "tar.gz",
			makeData:   func(t *testing.T) []byte { return buildGzipBytes(t, rawTar) },
		},
		{
			name:       "tar.gz extensionless",
			filename:   "download",
			wantFormat: "tar.gz",
			makeData:   func(t *testing.T) []byte { return buildGzipBytes(t, rawTar) },
		},
		{
			name:       "tar.bz2",
			filename:   "proj.tar.bz2",
			wantFormat: "tar.bz2",
			makeData: func(t *testing.T) []byte {
				return compressWithCommand(t, "bzip2", []string{"-c"}, rawTar)
			},
		},
		{
			name:       "tar.xz",
			filename:   "proj.tar.xz",
			wantFormat: "tar.xz",
			makeData: func(t *testing.T) []byte {
				return compressWithCommand(t, "xz", []string{"-c"}, rawTar)
			},
		},
		{
			name:       "tar.zst",
			filename:   "proj.tar.zst",
			wantFormat: "tar.zst",
			makeData: func(t *testing.T) []byte {
				return compressWithCommand(t, "zstd", []string{"-c", "-q"}, rawTar)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := t.TempDir()
			payload := tc.makeData(t)
			report, err := ingest(bytes.NewReader(payload), ingestOptions{
				Dir:      dest,
				Filename: tc.filename,
			})
			if err != nil {
				t.Fatalf("ingest() = %v", err)
			}
			if report.Format != tc.wantFormat {
				t.Fatalf("report.Format = %q, want %q", report.Format,
					tc.wantFormat)
			}
			got, err := os.ReadFile(filepath.Join(dest, "proj/sub/code.go"))
			if err != nil || string(got) != "package main\n" {
				t.Fatalf("extracted file = %q, %v", got, err)
			}
			assertNoIngestTempEntries(t, dest)
		})
	}
}

func TestIngestSingleCompressedFiles(t *testing.T) {
	plain := []byte("plain single file payload\n")
	cases := []struct {
		name       string
		filename   string
		wantFile   string
		wantFormat string
		makeData   func(t *testing.T) []byte
	}{
		{
			name:       "gzip named",
			filename:   "notes.txt.gz",
			wantFile:   "notes.txt",
			wantFormat: "gz",
			makeData:   func(t *testing.T) []byte { return buildGzipBytes(t, plain) },
		},
		{
			name:       "gzip extensionless",
			filename:   "",
			wantFile:   "download",
			wantFormat: "gz",
			makeData:   func(t *testing.T) []byte { return buildGzipBytes(t, plain) },
		},
		{
			name:       "bzip2",
			filename:   "data.json.bz2",
			wantFile:   "data.json",
			wantFormat: "bz2",
			makeData: func(t *testing.T) []byte {
				return compressWithCommand(t, "bzip2", []string{"-c"}, plain)
			},
		},
		{
			name:       "xz",
			filename:   "dump.sql.xz",
			wantFile:   "dump.sql",
			wantFormat: "xz",
			makeData: func(t *testing.T) []byte {
				return compressWithCommand(t, "xz", []string{"-c"}, plain)
			},
		},
		{
			name:       "zstd",
			filename:   "blob.bin.zst",
			wantFile:   "blob.bin",
			wantFormat: "zst",
			makeData: func(t *testing.T) []byte {
				return compressWithCommand(t, "zstd", []string{"-c", "-q"}, plain)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := t.TempDir()
			payload := tc.makeData(t)
			report, err := ingest(bytes.NewReader(payload), ingestOptions{
				Dir:      dest,
				Filename: tc.filename,
			})
			if err != nil {
				t.Fatalf("ingest() = %v", err)
			}
			if report.Format != tc.wantFormat || report.Entries != 1 {
				t.Fatalf("report = %+v", report)
			}
			got, err := os.ReadFile(filepath.Join(dest, tc.wantFile))
			if err != nil || !bytes.Equal(got, plain) {
				t.Fatalf("ReadFile(%s) = %q, %v", tc.wantFile, got, err)
			}
			assertNoIngestTempEntries(t, dest)
		})
	}
}

func TestIngestCorruptCompressedStreamsFail(t *testing.T) {
	raw := []byte("some payload data to compress and then truncate")
	cases := []struct {
		name string
		data []byte
	}{
		{
			name: "truncated gzip",
			data: buildGzipBytes(t, raw)[:12],
		},
		{
			name: "truncated xz",
			data: compressWithCommand(t, "xz", []string{"-c"}, raw)[:16],
		},
		{
			name: "truncated zstd",
			data: compressWithCommand(t, "zstd", []string{"-c", "-q"}, raw)[:12],
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := t.TempDir()
			if _, err := ingest(bytes.NewReader(tc.data), ingestOptions{
				Dir:      dest,
				Filename: "corrupt.bin",
			}); err == nil {
				t.Fatalf("ingest(%s) succeeded, want error", tc.name)
			}
			entries, _ := os.ReadDir(dest)
			if len(entries) != 0 {
				t.Fatalf("leftover entries after failure: %v", entries)
			}
		})
	}

	t.Run("tar.gz with bad trailing CRC leaves destination empty",
		func(t *testing.T) {
			dest := t.TempDir()
			payload := buildGzipBytes(t, buildTarBytes(t, []testTarEntry{
				{name: "pkg/file.txt", body: "content"},
			}))
			// Flip a bit in the trailing 8-byte gzip checksum footer.
			corrupted := append([]byte(nil), payload...)
			corrupted[len(corrupted)-5] ^= 0xff
			if _, err := ingest(bytes.NewReader(corrupted), ingestOptions{
				Dir:      dest,
				Filename: "bad-crc.tar.gz",
			}); err == nil {
				t.Fatal("ingest() succeeded on bad gzip CRC, want error")
			}
			entries, _ := os.ReadDir(dest)
			if len(entries) != 0 {
				t.Fatalf("leftover entries after bad CRC: %v", entries)
			}
		})
}

func TestIngestZipFormatsAndModes(t *testing.T) {
	dest := t.TempDir()
	archive := buildZipBytes(t, []testZipEntry{
		{name: "pkg/", mode: fs.ModeDir | 0o755},
		{name: "pkg/run.sh", body: "#!/bin/sh\n", mode: fs.ModeSetuid | 0o755},
		{name: "pkg/alias", body: "run.sh", mode: fs.ModeSymlink | 0o777},
		{name: "pkg/plain.txt", body: "text"},
	})

	report, err := ingest(bytes.NewReader(archive), ingestOptions{
		Dir:      dest,
		Filename: "download",
	})
	if err != nil {
		t.Fatalf("ingest(zip) = %v", err)
	}
	if report.Format != "zip" || report.Unwrapped {
		t.Fatalf("report = %+v", report)
	}
	info, err := os.Stat(filepath.Join(dest, "pkg/run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&fs.ModeSetuid != 0 || info.Mode().Perm() != 0o755 {
		t.Fatalf("pkg/run.sh mode = %v", info.Mode())
	}
	target, err := os.Readlink(filepath.Join(dest, "pkg/alias"))
	if err != nil || target != "run.sh" {
		t.Fatalf("Readlink(pkg/alias) = %q, %v", target, err)
	}
	assertNoIngestTempEntries(t, dest)

	t.Run("empty zip", func(t *testing.T) {
		emptyDest := t.TempDir()
		emptyZip := buildZipBytes(t, nil)
		rep, err := ingest(bytes.NewReader(emptyZip), ingestOptions{
			Dir:      emptyDest,
			Filename: "empty.zip",
		})
		if err != nil {
			t.Fatalf("ingest(empty zip) = %v", err)
		}
		if rep.Format != "zip" || rep.Entries != 0 {
			t.Fatalf("report = %+v", rep)
		}
	})
}

func TestIngestUnwrapBehavior(t *testing.T) {
	t.Run("preserves top-level dir by default", func(t *testing.T) {
		dest := t.TempDir()
		archive := buildTarBytes(t, []testTarEntry{
			{name: "repo-v1/main.go", body: "package main\n"},
			{name: "repo-v1/sub/util.go", body: "package sub\n"},
		})
		report, err := ingest(bytes.NewReader(archive), ingestOptions{
			Dir: dest,
		})
		if err != nil {
			t.Fatalf("ingest() = %v", err)
		}
		if report.Unwrapped {
			t.Fatal("report.Unwrapped = true, want false by default")
		}
		if _, err := os.Stat(filepath.Join(dest, "repo-v1/main.go")); err != nil {
			t.Fatalf("expected repo-v1/main.go: %v", err)
		}
	})

	t.Run("unwraps single top-level dir including nested same name and readonly",
		func(t *testing.T) {
			dest := t.TempDir()
			makeDirTreeWritableForCleanup(t, dest)
			archive := buildTarBytes(t, []testTarEntry{
				{name: "pkg", typeflag: tar.TypeDir, mode: 0o555},
				{name: "pkg/pkg", typeflag: tar.TypeDir, mode: 0o555},
				{name: "pkg/pkg/main.go", body: "package pkg\n"},
				{name: "pkg/README.md", body: "readme"},
			})
			report, err := ingest(bytes.NewReader(archive), ingestOptions{
				Dir:    dest,
				Unwrap: true,
			})
			if err != nil {
				t.Fatalf("ingest(--unwrap) = %v", err)
			}
			if !report.Unwrapped {
				t.Fatal("report.Unwrapped = false, want true")
			}
			got, err := os.ReadFile(filepath.Join(dest, "pkg/main.go"))
			if err != nil || string(got) != "package pkg\n" {
				t.Fatalf("pkg/main.go = %q, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(dest, "README.md")); err != nil {
				t.Fatalf("expected README.md at root: %v", err)
			}
			dirInfo, err := os.Stat(filepath.Join(dest, "pkg"))
			if err != nil || dirInfo.Mode().Perm() != 0o555 {
				t.Fatalf("unwrapped pkg mode = %o, %v; want 555",
					dirInfo.Mode().Perm(), err)
			}
			assertNoIngestTempEntries(t, dest)
		})

	t.Run("does not unwrap when root has sibling file", func(t *testing.T) {
		dest := t.TempDir()
		archive := buildZipBytes(t, []testZipEntry{
			{name: "repo/main.go", body: "package main\n"},
			{name: "LICENSE", body: "MIT"},
		})
		report, err := ingest(bytes.NewReader(archive), ingestOptions{
			Dir:    dest,
			Unwrap: true,
		})
		if err != nil {
			t.Fatalf("ingest() = %v", err)
		}
		if report.Unwrapped {
			t.Fatal("report.Unwrapped = true, want false")
		}
		if _, err := os.Stat(filepath.Join(dest, "repo/main.go")); err != nil {
			t.Fatalf("expected repo/main.go: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dest, "LICENSE")); err != nil {
			t.Fatalf("expected LICENSE: %v", err)
		}
	})

	t.Run("does not unwrap single top-level file", func(t *testing.T) {
		dest := t.TempDir()
		archive := buildTarBytes(t, []testTarEntry{
			{name: "solo.txt", body: "only file"},
		})
		report, err := ingest(bytes.NewReader(archive), ingestOptions{
			Dir:    dest,
			Unwrap: true,
		})
		if err != nil {
			t.Fatalf("ingest() = %v", err)
		}
		if report.Unwrapped {
			t.Fatal("report.Unwrapped = true, want false")
		}
		if _, err := os.Stat(filepath.Join(dest, "solo.txt")); err != nil {
			t.Fatalf("expected solo.txt: %v", err)
		}
	})

	t.Run("rejects symlink escaping after unwrap", func(t *testing.T) {
		dest := t.TempDir()
		archive := buildTarBytes(t, []testTarEntry{
			{name: "pkg/good.txt", body: "ok"},
			{name: "pkg/escape", typeflag: tar.TypeSymlink,
				linkname: "../outside"},
		})
		if _, err := ingest(bytes.NewReader(archive), ingestOptions{
			Dir:    dest,
			Unwrap: true,
		}); err == nil {
			t.Fatal("ingest() allowed symlink escaping after unwrap")
		}
		entries, _ := os.ReadDir(dest)
		if len(entries) != 0 {
			t.Fatalf("leftover entries after unwrap rejection: %v", entries)
		}
	})
}

func TestIngestRejectsTarAttacks(t *testing.T) {
	attacks := []struct {
		name    string
		entries []testTarEntry
	}{
		{
			name: "parent traversal",
			entries: []testTarEntry{
				{name: "../escape.txt", body: "evil"},
			},
		},
		{
			name: "nested parent traversal",
			entries: []testTarEntry{
				{name: "a/b/../../../escape.txt", body: "evil"},
			},
		},
		{
			name: "in-path dotdot",
			entries: []testTarEntry{
				{name: "a/../b.txt", body: "evil"},
			},
		},
		{
			name: "absolute path",
			entries: []testTarEntry{
				{name: "/etc/evil", body: "evil"},
			},
		},
		{
			name: "absolute symlink",
			entries: []testTarEntry{
				{name: "link", typeflag: tar.TypeSymlink,
					linkname: "/etc/passwd"},
			},
		},
		{
			name: "relative escaping symlink",
			entries: []testTarEntry{
				{name: "sub/link", typeflag: tar.TypeSymlink,
					linkname: "../../escape"},
			},
		},
		{
			name: "chained symlink escape",
			entries: []testTarEntry{
				{name: "a/c", typeflag: tar.TypeSymlink, linkname: ".."},
				{name: "a/b/link", typeflag: tar.TypeSymlink,
					linkname: "../c/.."},
			},
		},
		{
			name: "symlink loop",
			entries: []testTarEntry{
				{name: "a", typeflag: tar.TypeSymlink, linkname: "b"},
				{name: "b", typeflag: tar.TypeSymlink, linkname: "a"},
			},
		},
		{
			name: "write through symlink parent",
			entries: []testTarEntry{
				{name: "real", typeflag: tar.TypeDir},
				{name: "alias", typeflag: tar.TypeSymlink, linkname: "real"},
				{name: "alias/file.txt", body: "through-link"},
			},
		},
		{
			name: "hardlink traversal",
			entries: []testTarEntry{
				{name: "evil", typeflag: tar.TypeLink,
					linkname: "../outside"},
			},
		},
		{
			name: "hardlink to symlink",
			entries: []testTarEntry{
				{name: "a.txt", body: "ok"},
				{name: "sym", typeflag: tar.TypeSymlink, linkname: "a.txt"},
				{name: "hard", typeflag: tar.TypeLink, linkname: "sym"},
			},
		},
		{
			name: "hardlink to directory",
			entries: []testTarEntry{
				{name: "dir", typeflag: tar.TypeDir},
				{name: "hard", typeflag: tar.TypeLink, linkname: "dir"},
			},
		},
		{
			name: "hardlink through symlink parent",
			entries: []testTarEntry{
				{name: "dir", typeflag: tar.TypeDir},
				{name: "dir/file.txt", body: "ok"},
				{name: "alias", typeflag: tar.TypeSymlink, linkname: "dir"},
				{name: "hard", typeflag: tar.TypeLink,
					linkname: "alias/file.txt"},
			},
		},
		{
			name: "self-referencing hardlink",
			entries: []testTarEntry{
				{name: "file.txt", body: "ok"},
				{name: "file.txt", typeflag: tar.TypeLink,
					linkname: "file.txt"},
			},
		},
		{
			name: "character device",
			entries: []testTarEntry{
				{name: "null", typeflag: tar.TypeChar},
			},
		},
		{
			name: "fifo entry",
			entries: []testTarEntry{
				{name: "pipe", typeflag: tar.TypeFifo},
			},
		},
	}

	for _, tc := range attacks {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "workspace")
			if err := os.Mkdir(dest, 0o755); err != nil {
				t.Fatal(err)
			}
			archive := buildTarBytes(t, tc.entries)
			if _, err := ingest(bytes.NewReader(archive), ingestOptions{
				Dir: dest,
			}); err == nil {
				t.Fatalf("ingest() allowed attack %q", tc.name)
			}
			entries, _ := os.ReadDir(dest)
			if len(entries) != 0 {
				t.Fatalf("leftover entries in workspace after %q: %v",
					tc.name, entries)
			}
			parentEntries, _ := os.ReadDir(parent)
			if len(parentEntries) != 1 || parentEntries[0].Name() != "workspace" {
				t.Fatalf("files escaped into parent dir after %q: %v",
					tc.name, parentEntries)
			}
		})
	}
}

func TestIngestRejectsZipAttacks(t *testing.T) {
	attacks := []struct {
		name    string
		entries []testZipEntry
	}{
		{
			name: "zip slip",
			entries: []testZipEntry{
				{name: "../escape.txt", body: "evil"},
			},
		},
		{
			name: "absolute path",
			entries: []testZipEntry{
				{name: "/tmp/escape.txt", body: "evil"},
			},
		},
		{
			name: "escaping symlink",
			entries: []testZipEntry{
				{name: "link", body: "../outside",
					mode: fs.ModeSymlink | 0o777},
			},
		},
		{
			name: "chained symlink escape",
			entries: []testZipEntry{
				{name: "a/c", body: "..", mode: fs.ModeSymlink | 0o777},
				{name: "a/b/link", body: "../c/..",
					mode: fs.ModeSymlink | 0o777},
			},
		},
		{
			name: "named pipe entry",
			entries: []testZipEntry{
				{name: "fifo", mode: fs.ModeNamedPipe | 0o644},
			},
		},
	}

	for _, tc := range attacks {
		t.Run(tc.name, func(t *testing.T) {
			dest := t.TempDir()
			archive := buildZipBytes(t, tc.entries)
			if _, err := ingest(bytes.NewReader(archive), ingestOptions{
				Dir: dest,
			}); err == nil {
				t.Fatalf("ingest(zip) allowed attack %q", tc.name)
			}
			entries, _ := os.ReadDir(dest)
			if len(entries) != 0 {
				t.Fatalf("leftover entries after zip attack %q: %v",
					tc.name, entries)
			}
		})
	}
}

func TestIngestLimits(t *testing.T) {
	t.Run("input exceeds max-bytes", func(t *testing.T) {
		dest := t.TempDir()
		_, err := ingest(bytes.NewReader(bytes.Repeat([]byte("a"), 200)),
			ingestOptions{Dir: dest, Filename: "big.bin", MaxBytes: 100})
		if err == nil {
			t.Fatal("ingest() allowed input exceeding max-bytes")
		}
		entries, _ := os.ReadDir(dest)
		if len(entries) != 0 {
			t.Fatalf("leftover entries: %v", entries)
		}
	})

	t.Run("gzipped tar bomb exceeds max-bytes", func(t *testing.T) {
		dest := t.TempDir()
		bigBody := strings.Repeat("A", 32*1024)
		archive := buildGzipBytes(t, buildTarBytes(t, []testTarEntry{
			{name: "bomb.txt", body: bigBody},
		}))
		_, err := ingest(bytes.NewReader(archive), ingestOptions{
			Dir:      dest,
			Filename: "bomb.tar.gz",
			MaxBytes: 4096,
		})
		if err == nil {
			t.Fatal("ingest() allowed tar.gz bomb exceeding max-bytes")
		}
		entries, _ := os.ReadDir(dest)
		if len(entries) != 0 {
			t.Fatalf("leftover entries: %v", entries)
		}
	})

	t.Run("small max-bytes below 512 still sniffs tar.gz", func(t *testing.T) {
		dest := t.TempDir()
		archive := buildGzipBytes(t, buildTarBytes(t, []testTarEntry{
			{name: "tiny.txt", body: "hello"},
		}))
		report, err := ingest(bytes.NewReader(archive), ingestOptions{
			Dir:      dest,
			Filename: "download",
			MaxBytes: 200,
		})
		if err != nil {
			t.Fatalf("ingest(small max-bytes tar.gz) = %v", err)
		}
		if report.Format != "tar.gz" || report.Bytes != 5 {
			t.Fatalf("report = %+v", report)
		}

		dest2 := t.TempDir()
		single := buildGzipBytes(t, bytes.Repeat([]byte("b"), 250))
		if _, err := ingest(bytes.NewReader(single), ingestOptions{
			Dir:      dest2,
			Filename: "too-big.txt.gz",
			MaxBytes: 200,
		}); err == nil {
			t.Fatal("ingest() allowed single gzip exceeding 200-byte limit")
		}
	})

	t.Run("zip bomb exceeds max-bytes", func(t *testing.T) {
		dest := t.TempDir()
		bigBody := strings.Repeat("Z", 32*1024)
		archive := buildZipBytes(t, []testZipEntry{
			{name: "bomb.txt", body: bigBody},
		})
		_, err := ingest(bytes.NewReader(archive), ingestOptions{
			Dir:      dest,
			Filename: "bomb.zip",
			MaxBytes: 4096,
		})
		if err == nil {
			t.Fatal("ingest() allowed zip bomb exceeding max-bytes")
		}
		entries, _ := os.ReadDir(dest)
		if len(entries) != 0 {
			t.Fatalf("leftover entries: %v", entries)
		}
	})

	t.Run("single compressed file exceeds max-bytes", func(t *testing.T) {
		dest := t.TempDir()
		archive := buildGzipBytes(t, bytes.Repeat([]byte("X"), 32*1024))
		_, err := ingest(bytes.NewReader(archive), ingestOptions{
			Dir:      dest,
			Filename: "bomb.txt.gz",
			MaxBytes: 4096,
		})
		if err == nil {
			t.Fatal("ingest() allowed compressed file exceeding max-bytes")
		}
		entries, _ := os.ReadDir(dest)
		if len(entries) != 0 {
			t.Fatalf("leftover entries: %v", entries)
		}
	})

	t.Run("tar exceeds max-entries", func(t *testing.T) {
		dest := t.TempDir()
		archive := buildTarBytes(t, []testTarEntry{
			{name: "a.txt", body: "1"},
			{name: "b.txt", body: "2"},
			{name: "c.txt", body: "3"},
		})
		_, err := ingest(bytes.NewReader(archive), ingestOptions{
			Dir:        dest,
			MaxEntries: 2,
		})
		if err == nil {
			t.Fatal("ingest() allowed tar exceeding max-entries")
		}
		entries, _ := os.ReadDir(dest)
		if len(entries) != 0 {
			t.Fatalf("leftover entries: %v", entries)
		}
	})

	t.Run("zip exceeds max-entries", func(t *testing.T) {
		dest := t.TempDir()
		archive := buildZipBytes(t, []testZipEntry{
			{name: "a.txt", body: "1"},
			{name: "b.txt", body: "2"},
			{name: "c.txt", body: "3"},
		})
		_, err := ingest(bytes.NewReader(archive), ingestOptions{
			Dir:        dest,
			MaxEntries: 2,
		})
		if err == nil {
			t.Fatal("ingest() allowed zip exceeding max-entries")
		}
		entries, _ := os.ReadDir(dest)
		if len(entries) != 0 {
			t.Fatalf("leftover entries: %v", entries)
		}
	})
}

func TestRunIngestCLI(t *testing.T) {
	dest := t.TempDir()
	archive := buildGzipBytes(t, buildTarBytes(t, []testTarEntry{
		{name: "app-1.0/hello.txt", body: "hi"},
	}))
	var stdout, stderr bytes.Buffer
	code := runIngest([]string{
		"--dir", dest,
		"--filename", "app-1.0.tar.gz",
		"--unwrap",
	}, bytes.NewReader(archive), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runIngest() = %d, want 0; stderr: %s", code, stderr.String())
	}
	var report ingestReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("json.Unmarshal(%q) = %v", stdout.String(), err)
	}
	if report.Format != "tar.gz" || !report.Unwrapped || report.Bytes != 2 {
		t.Fatalf("report = %+v", report)
	}
	got, err := os.ReadFile(filepath.Join(dest, "hello.txt"))
	if err != nil || string(got) != "hi" {
		t.Fatalf("hello.txt = %q, %v", got, err)
	}

	for _, badArgs := range [][]string{
		{"--bogus"},
		{"positional"},
		{"--max-bytes", "0"},
		{"--max-entries", "0"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := runIngest(badArgs, strings.NewReader(""), &stdout,
			&stderr); code != 2 {
			t.Fatalf("runIngest(%v) = %d, want 2", badArgs, code)
		}
	}

	stdout.Reset()
	stderr.Reset()
	badTar := buildTarBytes(t, []testTarEntry{
		{name: "../evil", body: "x"},
	})
	if code := runIngest([]string{"--dir", dest}, bytes.NewReader(badTar),
		&stdout, &stderr); code != 1 {
		t.Fatalf("runIngest(bad tar) = %d, want 1", code)
	}
}
