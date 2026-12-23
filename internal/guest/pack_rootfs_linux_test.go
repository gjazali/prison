//go:build linux

package guest

import (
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

func TestApplyWhiteoutRejectsTraversalAndEmptyNames(t *testing.T) {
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
	if err := os.WriteFile(child, []byte("child"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{".wh.", ".wh..", ".wh..."} {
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
}
