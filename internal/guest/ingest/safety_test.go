package ingest

import (
	"archive/tar"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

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
			if _, err := Ingest(bytes.NewReader(archive), Options{
				Dir: dest,
			}); err == nil {
				t.Fatalf("Ingest() allowed attack %q", tc.name)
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
			if _, err := Ingest(bytes.NewReader(archive), Options{
				Dir: dest,
			}); err == nil {
				t.Fatalf("Ingest(zip) allowed attack %q", tc.name)
			}
			entries, _ := os.ReadDir(dest)
			if len(entries) != 0 {
				t.Fatalf("leftover entries after zip attack %q: %v",
					tc.name, entries)
			}
		})
	}
}
