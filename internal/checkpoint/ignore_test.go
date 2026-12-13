package checkpoint

import (
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

func TestIgnoreMatches(t *testing.T) {
	cases := []struct {
		patterns    []string
		path        string
		isDirectory bool
		want        bool
	}{
		{patterns: []string{".git/"}, path: ".git", isDirectory: true,
			want: true},
		{patterns: []string{".git/"}, path: ".git", isDirectory: false},
		{patterns: []string{".git/"}, path: "src/.git", isDirectory: true,
			want: true},
		{patterns: []string{".DS_Store"}, path: "a/b/.DS_Store", want: true},
		{patterns: []string{"*.pyc"}, path: "pkg/module.pyc", want: true},
		{patterns: []string{"*.pyc"}, path: "pkg/module.py"},
		{patterns: []string{"*.partial"}, path: "notes.txt.partial", want: true},
		{patterns: []string{"build/out"}, path: "build/out", want: true},
		{patterns: []string{"build/out"}, path: "src/build/out"},
		{patterns: []string{"build/*"}, path: "build/one", want: true},
		{patterns: []string{"build/*"}, path: "build/one/two", want: true},
		{patterns: []string{"src/*/generated"}, path: "src/api/generated",
			want: true},
		{patterns: []string{"src/*/generated"}, path: "src/api/deep/generated"},
		{patterns: []string{"logs/tmp/"}, path: "logs/tmp", isDirectory: true,
			want: true},
		{patterns: []string{"logs/tmp/"}, path: "logs/tmp",
			isDirectory: false},
		{patterns: []string{"Build"}, path: "build", isDirectory: true},
		{patterns: []string{"/"}, path: "anything"},
		{patterns: []string{"target/"}, path: "", isDirectory: true},
	}
	for _, testCase := range cases {
		ignore := NewIgnore(testCase.patterns)
		got := ignore.Matches(testCase.path, testCase.isDirectory)
		if got != testCase.want {
			t.Errorf("NewIgnore(%q).Matches(%q, %v) = %v, want %v",
				testCase.patterns, testCase.path, testCase.isDirectory,
				got, testCase.want)
		}
	}
}

func TestIgnoreNilExcludesNothing(t *testing.T) {
	var ignore *Ignore
	if ignore.Matches(".git", true) {
		t.Error("nil Matches(\".git\") = true, want false")
	}
}

func TestDefaultIgnoresCoverTemporaryNames(t *testing.T) {
	ignore := NewIgnore(DefaultIgnores)
	for _, path := range []string{
		"src/main.go.prison-partial", "src/main.go.partial", ".DS_Store",
	} {
		if !ignore.Matches(path, false) {
			t.Errorf("Matches(%q) = false, want true", path)
		}
	}
	if !ignore.Matches(".git", true) {
		t.Error("Matches(\".git\") = false, want true")
	}
}

func TestScanRespectsGitignoreAndGitExclude(t *testing.T) {
	store := newTestStore(t)
	store.UseGitignore = true

	writeProjectFile(t, store, ".git/HEAD", "ref: refs/heads/main\n", 0o644)
	writeProjectFile(t, store, ".git/info/exclude", "local-only.txt\n", 0o644)
	writeProjectFile(t, store, ".gitignore",
		"# comment\n"+
			"node_modules/\n"+
			"/dist\n"+
			"*.log\n"+
			"!important.log\n"+
			"cache/**\n"+
			"!cache/keep.txt\n"+
			"**/generated.go\n"+
			"\\#literal.txt\n"+
			"trailing\\ \n",
		0o644)
	writeProjectFile(t, store, "apps/web/.gitignore",
		"*.snap\n"+
			"/public/build\n",
		0o644)

	// Excluded paths
	writeProjectFile(t, store, "local-only.txt", "x\n", 0o644)
	writeProjectFile(t, store, "node_modules/pkg/index.js", "x\n", 0o644)
	writeProjectFile(t, store, "apps/web/node_modules/lib.js", "x\n", 0o644)
	writeProjectFile(t, store, "dist/app.js", "x\n", 0o644)
	writeProjectFile(t, store, "debug.log", "x\n", 0o644)
	writeProjectFile(t, store, "apps/debug.log", "x\n", 0o644)
	writeProjectFile(t, store, "cache/drop.txt", "x\n", 0o644)
	writeProjectFile(t, store, "cache/sub/drop.txt", "x\n", 0o644)
	writeProjectFile(t, store, "pkg/api/generated.go", "x\n", 0o644)
	writeProjectFile(t, store, "#literal.txt", "x\n", 0o644)
	writeProjectFile(t, store, "trailing ", "x\n", 0o644)
	writeProjectFile(t, store, "apps/web/ui.snap", "x\n", 0o644)
	writeProjectFile(t, store, "apps/web/public/build/out.js", "x\n", 0o644)

	// Kept paths
	writeProjectFile(t, store, "important.log", "keep\n", 0o644)
	writeProjectFile(t, store, "cache/keep.txt", "keep\n", 0o644)
	writeProjectFile(t, store, "src/dist/kept.js", "keep\n", 0o644)
	writeProjectFile(t, store, "root.snap", "keep\n", 0o644)

	manifest, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	want := []string{
		".gitignore",
		"apps",
		"apps/web",
		"apps/web/.gitignore",
		"apps/web/public",
		"cache",
		"cache/keep.txt",
		"important.log",
		"pkg",
		"pkg/api",
		"root.snap",
		"src",
		"src/dist",
		"src/dist/kept.js",
	}
	if got := manifestPaths(manifest); !slices.Equal(got, want) {
		t.Errorf("Scan with UseGitignore =\n%v\nwant:\n%v", got, want)
	}
}

func TestScanGitignoreSkipsFIFOSafely(t *testing.T) {
	store := newTestStore(t)
	store.UseGitignore = true
	writeProjectFile(t, store, "ok.txt", "ok\n", 0o644)
	if err := syscall.Mkfifo(filepath.Join(store.Project, ".gitignore"), 0o644); err != nil {
		t.Skipf("Mkfifo: %v", err)
	}

	manifest, skipped, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if got := manifestPaths(manifest); !slices.Equal(got, []string{"ok.txt"}) {
		t.Errorf("manifest = %v, want [ok.txt]", got)
	}
	if len(skipped) != 1 || skipped[0].Path != ".gitignore" {
		t.Errorf("skipped = %+v, want [.gitignore]", skipped)
	}
}
