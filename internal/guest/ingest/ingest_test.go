package ingest

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/machine"
)

func TestIngestPlainFileAndNoExtract(t *testing.T) {
	t.Run("plain script", func(t *testing.T) {
		dest := t.TempDir()
		body := "#!/bin/sh\necho hello\n"
		report, err := Ingest(strings.NewReader(body), Options{
			Dir:      dest,
			Filename: "/tmp/sub/install.sh",
		})
		if err != nil {
			t.Fatalf("Ingest() = %v", err)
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
		report, err := Ingest(bytes.NewReader(payload), Options{
			Dir:       dest,
			Filename:  "release.tar.gz",
			NoExtract: true,
		})
		if err != nil {
			t.Fatalf("Ingest() = %v", err)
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
		_, err := Ingest(strings.NewReader("new"), Options{
			Dir:      dest,
			Filename: "script.sh",
		})
		if err == nil {
			t.Fatal("Ingest() succeeded over existing file, want error")
		}
		got, _ := os.ReadFile(filepath.Join(dest, "script.sh"))
		if string(got) != "old" {
			t.Fatalf("existing file changed to %q", got)
		}
		assertNoIngestTempEntries(t, dest)
	})
}

func TestIngestUnwrapBehavior(t *testing.T) {
	t.Run("preserves top-level dir by default", func(t *testing.T) {
		dest := t.TempDir()
		archive := buildTarBytes(t, []testTarEntry{
			{name: "repo-v1/main.go", body: "package main\n"},
			{name: "repo-v1/sub/util.go", body: "package sub\n"},
		})
		report, err := Ingest(bytes.NewReader(archive), Options{
			Dir: dest,
		})
		if err != nil {
			t.Fatalf("Ingest() = %v", err)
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
			report, err := Ingest(bytes.NewReader(archive), Options{
				Dir:    dest,
				Unwrap: true,
			})
			if err != nil {
				t.Fatalf("Ingest(--unwrap) = %v", err)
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
		report, err := Ingest(bytes.NewReader(archive), Options{
			Dir:    dest,
			Unwrap: true,
		})
		if err != nil {
			t.Fatalf("Ingest() = %v", err)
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
		report, err := Ingest(bytes.NewReader(archive), Options{
			Dir:    dest,
			Unwrap: true,
		})
		if err != nil {
			t.Fatalf("Ingest() = %v", err)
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
		if _, err := Ingest(bytes.NewReader(archive), Options{
			Dir:    dest,
			Unwrap: true,
		}); err == nil {
			t.Fatal("Ingest() allowed symlink escaping after unwrap")
		}
		entries, _ := os.ReadDir(dest)
		if len(entries) != 0 {
			t.Fatalf("leftover entries after unwrap rejection: %v", entries)
		}
	})
}

func TestRunIngestCLI(t *testing.T) {
	dest := t.TempDir()
	archive := buildGzipBytes(t, buildTarBytes(t, []testTarEntry{
		{name: "app-1.0/hello.txt", body: "hi"},
	}))
	var stdout, stderr bytes.Buffer
	code := Run([]string{
		"--dir", dest,
		"--filename", "app-1.0.tar.gz",
		"--unwrap",
	}, bytes.NewReader(archive), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("Run() = %d, want 0; stderr: %s", code, stderr.String())
	}
	var report machine.IngestResult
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
		if code := Run(badArgs, strings.NewReader(""), &stdout,
			&stderr); code != 2 {
			t.Fatalf("Run(%v) = %d, want 2", badArgs, code)
		}
	}

	stdout.Reset()
	stderr.Reset()
	badTar := buildTarBytes(t, []testTarEntry{
		{name: "../evil", body: "x"},
	})
	if code := Run([]string{"--dir", dest}, bytes.NewReader(badTar),
		&stdout, &stderr); code != 1 {
		t.Fatalf("Run(bad tar) = %d, want 1", code)
	}
}
