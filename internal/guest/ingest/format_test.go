package ingest

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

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
			report, err := Ingest(bytes.NewReader(payload), Options{
				Dir:      dest,
				Filename: tc.filename,
			})
			if err != nil {
				t.Fatalf("Ingest() = %v", err)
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
			report, err := Ingest(bytes.NewReader(payload), Options{
				Dir:      dest,
				Filename: tc.filename,
			})
			if err != nil {
				t.Fatalf("Ingest() = %v", err)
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
			if _, err := Ingest(bytes.NewReader(tc.data), Options{
				Dir:      dest,
				Filename: "corrupt.bin",
			}); err == nil {
				t.Fatalf("Ingest(%s) succeeded, want error", tc.name)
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
			if _, err := Ingest(bytes.NewReader(corrupted), Options{
				Dir:      dest,
				Filename: "bad-crc.tar.gz",
			}); err == nil {
				t.Fatal("Ingest() succeeded on bad gzip CRC, want error")
			}
			entries, _ := os.ReadDir(dest)
			if len(entries) != 0 {
				t.Fatalf("leftover entries after bad CRC: %v", entries)
			}
		})
}
