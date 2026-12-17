//go:build linux

package guest

import "testing"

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
