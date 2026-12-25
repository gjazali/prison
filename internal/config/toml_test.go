package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestRefuseUnknownTOMLKeys(t *testing.T) {
	accepted := map[string][]string{
		"":       {"items", "free", "wild"},
		"items":  {"name"},
		"free":   nil,
		"wild":   nil,
		"wild.*": {"enabled"},
	}
	arrayTables := map[string]bool{
		"items": true,
	}

	type doc struct {
		Items []struct {
			Name string `toml:"name"`
		} `toml:"items"`
		Free struct{} `toml:"free"`
		Wild map[string]struct {
			Enabled bool `toml:"enabled"`
		} `toml:"wild"`
	}

	cases := []struct {
		name     string
		input    string
		rootName string
		want     string
	}{
		{
			name:     "unknown array table key",
			input:    "[[items]]\nname = \"a\"\nextra = 1\n",
			rootName: "manifest",
			want:     `unknown key "extra" in [[items]]. Use one of name`,
		},
		{
			name:     "unknown wildcard child key",
			input:    "[wild.alpha]\nunknown = true\n",
			rootName: "prison.toml",
			want:     `unknown key "unknown" in [wild.alpha]. Use one of enabled`,
		},
		{
			name:     "unknown top-level key without rootName",
			input:    "bogus = 1\n",
			rootName: "",
			want:     `unknown key "bogus". Use one of free, items, wild`,
		},
		{
			name:     "unknown top-level table with rootName",
			input:    "[other]\nx = 1\n",
			rootName: "the manifest",
			want:     `unknown table [other] in the manifest. Use one of free, items, wild`,
		},
		{
			name:     "freeform nil table ignores direct keys",
			input:    "[free]\nanything = \"ok\"\n",
			rootName: "prison.toml",
			want:     "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var target doc
			meta, err := toml.Decode(tc.input, &target)
			if err != nil {
				t.Fatalf("toml.Decode: %v", err)
			}
			err = RefuseUnknownTOMLKeys(meta, accepted, arrayTables, tc.rootName)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("RefuseUnknownTOMLKeys = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RefuseUnknownTOMLKeys = %v, want substring %q",
					err, tc.want)
			}
		})
	}
}

func TestFormatEnvironmentValue(t *testing.T) {
	valid := []struct {
		value any
		want  string
	}{
		{"hello", "hello"},
		{int64(42), "42"},
		{7, "7"},
		{0.5, "0.5"},
		{true, "true"},
	}
	for _, tc := range valid {
		got, err := FormatEnvironmentValue("env.X", tc.value)
		if err != nil || got != tc.want {
			t.Errorf("FormatEnvironmentValue(%T) = %q, %v, want %q",
				tc.value, got, err, tc.want)
		}
	}
	for _, bad := range []any{[]string{"a"}, "line1\nline2", "a\tb"} {
		if _, err := FormatEnvironmentValue("env.X", bad); err == nil {
			t.Errorf("FormatEnvironmentValue(%#v) = nil error, want error", bad)
		}
	}
}

func TestDerivedSchemasMatchSharedSections(t *testing.T) {
	for _, path := range []string{"prison", "inmates", "inmates.*", "mcp", "mcp.servers"} {
		projKeys, projOK := projectSchema.accepted[path]
		globKeys, globOK := globalSchema.accepted[path]
		if !projOK || !globOK {
			t.Fatalf("shared path %q missing: project=%v global=%v", path, projOK, globOK)
		}
		if !slices.Equal(projKeys, globKeys) {
			t.Fatalf("shared path %q keys differ: project=%v global=%v",
				path, projKeys, globKeys)
		}
		if (projKeys == nil) != (globKeys == nil) {
			t.Fatalf("shared path %q freeform flag differs", path)
		}
	}
	if !projectSchema.arrayTables["mcp.servers"] || !globalSchema.arrayTables["mcp.servers"] {
		t.Fatalf("mcp.servers must be marked as an array table in both schemas")
	}
	wantEnv, ok := projectSchema.accepted["environment"]
	if !ok || wantEnv != nil {
		t.Fatalf("project environment schema = (%v, %v), want (nil, true)", wantEnv, ok)
	}
	for _, freePath := range []string{"mcp.servers.env", "mcp.servers.headers"} {
		if keys, ok := projectSchema.accepted[freePath]; !ok || keys != nil {
			t.Fatalf("project %s schema = (%v, %v), want (nil, true)", freePath, keys, ok)
		}
		if keys, ok := globalSchema.accepted[freePath]; !ok || keys != nil {
			t.Fatalf("global %s schema = (%v, %v), want (nil, true)", freePath, keys, ok)
		}
	}
	empty := schemaFromStruct(nil)
	if len(empty.accepted) != 0 || len(empty.arrayTables) != 0 {
		t.Fatalf("schemaFromStruct(nil) = %+v, want empty", empty)
	}
}
