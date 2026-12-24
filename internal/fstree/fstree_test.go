package fstree

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
)

func TestExtractFSRoundTrip(t *testing.T) {
	source := fstest.MapFS{
		"Dockerfile":       &fstest.MapFile{Data: []byte("FROM scratch\n")},
		"scripts/setup.sh": &fstest.MapFile{Data: []byte("#!/bin/sh\n")},
		"a/b/c/deep.txt":   &fstest.MapFile{Data: []byte("deep")},
		"empty":            &fstest.MapFile{Data: []byte{}},
		".DS_Store":        &fstest.MapFile{Data: []byte("junk")},
		".git/config":      &fstest.MapFile{Data: []byte("[core]\n")},
		"a/__pycache__/x":  &fstest.MapFile{Data: []byte("bytes")},
		"node_modules/x":   &fstest.MapFile{Data: []byte("pad")},
	}
	destination := filepath.Join(t.TempDir(), "context")
	if err := ExtractFS(source, destination); err != nil {
		t.Fatalf("ExtractFS error = %v, want nil", err)
	}

	var arrived []string
	err := filepath.WalkDir(destination, func(
		name string, entry fs.DirEntry, err error,
	) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if info.Mode().Perm() != 0o755 {
				t.Errorf("%s mode = %v, want 0755", name, info.Mode().Perm())
			}
			return nil
		}
		if info.Mode().Perm() != 0o644 {
			t.Errorf("%s mode = %v, want 0644", name, info.Mode().Perm())
		}
		relative, err := filepath.Rel(destination, name)
		if err != nil {
			return err
		}
		arrived = append(arrived, filepath.ToSlash(relative))
		return nil
	})
	if err != nil {
		t.Fatalf("walking the extracted context: %v", err)
	}

	sort.Strings(arrived)
	want := []string{"Dockerfile", "a/b/c/deep.txt", "empty",
		"scripts/setup.sh"}
	if strings.Join(arrived, " ") != strings.Join(want, " ") {
		t.Fatalf("extracted %v, want %v", arrived, want)
	}
	for _, name := range want {
		contents, err := os.ReadFile(filepath.Join(destination,
			filepath.FromSlash(name)))
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		if string(contents) != string(source[name].Data) {
			t.Errorf("%s = %q, want the source data", name, contents)
		}
	}
}

func TestExtractFSReportsAnUnwritableDestination(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, []byte("in the way"), 0o644); err != nil {
		t.Fatalf("writing the blocking file: %v", err)
	}
	source := fstest.MapFS{
		"Dockerfile": &fstest.MapFile{Data: []byte("FROM scratch\n")},
	}
	if err := ExtractFS(source, filepath.Join(blocked, "context")); err == nil {
		t.Fatal("ExtractFS error = nil, want an error")
	}
}

func TestIsIgnored(t *testing.T) {
	for _, name := range []string{".git", ".DS_Store", "__pycache__", "node_modules"} {
		if !IsIgnored(name) {
			t.Errorf("IsIgnored(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"Dockerfile", "src", ".gitignore"} {
		if IsIgnored(name) {
			t.Errorf("IsIgnored(%q) = true, want false", name)
		}
	}
}
