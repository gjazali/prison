package ingest

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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

	report, err := Ingest(bytes.NewReader(archive), Options{
		Dir:      dest,
		Filename: "bundle.tar",
	})
	if err != nil {
		t.Fatalf("Ingest() = %v", err)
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
	report, err := Ingest(bytes.NewReader(emptyTar), Options{
		Dir:      dest,
		Filename: "workspace.tar",
	})
	if err != nil {
		t.Fatalf("Ingest(empty tar) = %v", err)
	}
	if report.Format != "tar" || report.Entries != 0 {
		t.Fatalf("report = %+v, want tar with 0 entries", report)
	}
	entries, err := os.ReadDir(dest)
	if err != nil || len(entries) != 0 {
		t.Fatalf("dest entries = %v, %v; want empty", entries, err)
	}
}

func TestIngestZipFormatsAndModes(t *testing.T) {
	dest := t.TempDir()
	archive := buildZipBytes(t, []testZipEntry{
		{name: "pkg/", mode: fs.ModeDir | 0o755},
		{name: "pkg/run.sh", body: "#!/bin/sh\n", mode: fs.ModeSetuid | 0o755},
		{name: "pkg/alias", body: "run.sh", mode: fs.ModeSymlink | 0o777},
		{name: "pkg/plain.txt", body: "text"},
	})

	report, err := Ingest(bytes.NewReader(archive), Options{
		Dir:      dest,
		Filename: "download",
	})
	if err != nil {
		t.Fatalf("Ingest(zip) = %v", err)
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
		rep, err := Ingest(bytes.NewReader(emptyZip), Options{
			Dir:      emptyDest,
			Filename: "empty.zip",
		})
		if err != nil {
			t.Fatalf("Ingest(empty zip) = %v", err)
		}
		if rep.Format != "zip" || rep.Entries != 0 {
			t.Fatalf("report = %+v", rep)
		}
	})
}

func TestIngestLimits(t *testing.T) {
	t.Run("input exceeds max-bytes", func(t *testing.T) {
		dest := t.TempDir()
		_, err := Ingest(bytes.NewReader(bytes.Repeat([]byte("a"), 200)),
			Options{Dir: dest, Filename: "big.bin", MaxBytes: 100})
		if err == nil {
			t.Fatal("Ingest() allowed input exceeding max-bytes")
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
		_, err := Ingest(bytes.NewReader(archive), Options{
			Dir:      dest,
			Filename: "bomb.tar.gz",
			MaxBytes: 4096,
		})
		if err == nil {
			t.Fatal("Ingest() allowed tar.gz bomb exceeding max-bytes")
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
		report, err := Ingest(bytes.NewReader(archive), Options{
			Dir:      dest,
			Filename: "download",
			MaxBytes: 200,
		})
		if err != nil {
			t.Fatalf("Ingest(small max-bytes tar.gz) = %v", err)
		}
		if report.Format != "tar.gz" || report.Bytes != 5 {
			t.Fatalf("report = %+v", report)
		}

		dest2 := t.TempDir()
		single := buildGzipBytes(t, bytes.Repeat([]byte("b"), 250))
		if _, err := Ingest(bytes.NewReader(single), Options{
			Dir:      dest2,
			Filename: "too-big.txt.gz",
			MaxBytes: 200,
		}); err == nil {
			t.Fatal("Ingest() allowed single gzip exceeding 200-byte limit")
		}
	})

	t.Run("zip bomb exceeds max-bytes", func(t *testing.T) {
		dest := t.TempDir()
		bigBody := strings.Repeat("Z", 32*1024)
		archive := buildZipBytes(t, []testZipEntry{
			{name: "bomb.txt", body: bigBody},
		})
		_, err := Ingest(bytes.NewReader(archive), Options{
			Dir:      dest,
			Filename: "bomb.zip",
			MaxBytes: 4096,
		})
		if err == nil {
			t.Fatal("Ingest() allowed zip bomb exceeding max-bytes")
		}
		entries, _ := os.ReadDir(dest)
		if len(entries) != 0 {
			t.Fatalf("leftover entries: %v", entries)
		}
	})

	t.Run("single compressed file exceeds max-bytes", func(t *testing.T) {
		dest := t.TempDir()
		archive := buildGzipBytes(t, bytes.Repeat([]byte("X"), 32*1024))
		_, err := Ingest(bytes.NewReader(archive), Options{
			Dir:      dest,
			Filename: "bomb.txt.gz",
			MaxBytes: 4096,
		})
		if err == nil {
			t.Fatal("Ingest() allowed compressed file exceeding max-bytes")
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
		_, err := Ingest(bytes.NewReader(archive), Options{
			Dir:        dest,
			MaxEntries: 2,
		})
		if err == nil {
			t.Fatal("Ingest() allowed tar exceeding max-entries")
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
		_, err := Ingest(bytes.NewReader(archive), Options{
			Dir:        dest,
			MaxEntries: 2,
		})
		if err == nil {
			t.Fatal("Ingest() allowed zip exceeding max-entries")
		}
		entries, _ := os.ReadDir(dest)
		if len(entries) != 0 {
			t.Fatalf("leftover entries: %v", entries)
		}
	})

	t.Run("math.MaxInt64 limit does not overflow", func(t *testing.T) {
		destPlain := t.TempDir()
		report, err := Ingest(strings.NewReader("plain payload"), Options{
			Dir:      destPlain,
			Filename: "plain.txt",
			MaxBytes: math.MaxInt64,
		})
		if err != nil || report.Bytes != int64(len("plain payload")) {
			t.Fatalf("Ingest(plain, MaxInt64) = %+v, %v", report, err)
		}

		destGZ := t.TempDir()
		gzPayload := buildGzipBytes(t, []byte("gzipped payload"))
		report, err = Ingest(bytes.NewReader(gzPayload), Options{
			Dir:      destGZ,
			Filename: "single.txt.gz",
			MaxBytes: math.MaxInt64,
		})
		if err != nil || report.Bytes != int64(len("gzipped payload")) {
			t.Fatalf("Ingest(gz, MaxInt64) = %+v, %v", report, err)
		}

		destTarGZ := t.TempDir()
		tarGZ := buildGzipBytes(t, buildTarBytes(t, []testTarEntry{
			{name: "dir/file.txt", body: "tar body"},
		}))
		report, err = Ingest(bytes.NewReader(tarGZ), Options{
			Dir:      destTarGZ,
			Filename: "bundle.tar.gz",
			MaxBytes: math.MaxInt64,
		})
		if err != nil || report.Format != "tar.gz" || report.Bytes != 8 {
			t.Fatalf("Ingest(tar.gz, MaxInt64) = %+v, %v", report, err)
		}

		destZip := t.TempDir()
		zipBytes := buildZipBytes(t, []testZipEntry{
			{name: "zip.txt", body: "zip body"},
		})
		report, err = Ingest(bytes.NewReader(zipBytes), Options{
			Dir:      destZip,
			Filename: "bundle.zip",
			MaxBytes: math.MaxInt64,
		})
		if err != nil || report.Format != "zip" || report.Bytes != 8 {
			t.Fatalf("Ingest(zip, MaxInt64) = %+v, %v", report, err)
		}

		limitErr := errors.New("limit exceeded")
		maxReader := &limitErrorReader{
			reader: strings.NewReader("hello"),
			limit:  math.MaxInt64,
			err:    limitErr,
		}
		got, err := io.ReadAll(maxReader)
		if err != nil || string(got) != "hello" {
			t.Fatalf("limitErrorReader(MaxInt64) = %q, %v", got, err)
		}

		tightReader := &limitErrorReader{
			reader: strings.NewReader("123456"),
			limit:  5,
			err:    limitErr,
		}
		if _, err := io.ReadAll(tightReader); !errors.Is(err, limitErr) {
			t.Fatalf("limitErrorReader(5) = %v, want %v", err, limitErr)
		}
		if _, err := tightReader.Read(make([]byte, 1)); !errors.Is(err, limitErr) {
			t.Fatalf("second Read after limit = %v, want %v", err, limitErr)
		}

		if gotLimit := tarStreamLimit(math.MaxInt64, math.MaxInt); gotLimit != maxAllowedIngestBytes {
			t.Fatalf("tarStreamLimit(MaxInt64, MaxInt) = %d, want %d",
				gotLimit, maxAllowedIngestBytes)
		}
	})
}
