package tomledit

import (
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestTokenizeAndDecodeStrings(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"basic", `"hello\nworld\t\"\\\""`, "hello\nworld\t\"\\\""},
		{"basic unicode", `"\u0041\U00000042"`, "AB"},
		{"literal", `'C:\Users\name'`, `C:\Users\name`},
		{"multi basic leading newline", "\"\"\"\nline1\nline2\"\"\"", "line1\nline2"},
		{"multi basic line ending backslash", "\"\"\"\\\n  api.example.com\\\n  \"\"\"", "api.example.com"},
		{"multi basic trailing quotes", `"""say "hi""""`, `say "hi"`},
		{"multi basic two trailing quotes", `"""a"""""`, `a""`},
		{"multi literal leading newline", "'''\nraw\\path'''", `raw\path`},
		{"multi literal trailing quotes", `'''it's ok''''`, `it's ok'`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tokens, err := tokenize(tc.raw)
			if err != nil {
				t.Fatalf("tokenize(%s): %v", tc.raw, err)
			}
			if len(tokens) != 2 || !tokens[0].kind.isString() {
				t.Fatalf("unexpected tokens: %+v", tokens)
			}
			got, err := decodeStringToken(tc.raw, tokens[0])
			if err != nil {
				t.Fatalf("decodeStringToken: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSetPreservesCommentsAndHandlesMultilineValues(t *testing.T) {
	src := `# Header
[box]
note = """
ports = [1]
[egress]
"""
raw = '''
ports = [2]
[egress]
'''
ports = [3000] # web
sudo = false # default

[[mcp.servers]]
name = "docs"
inmates = ["claude"]

[egress]
hosts = ["a.com"]
`
	updated, err := Set(src, []string{"box", "ports"}, FormatIntArray([]int{3000, 5173}))
	if err != nil {
		t.Fatalf("Set ports: %v", err)
	}
	updated, err = Set(updated, []string{"box", "sudo"}, "true")
	if err != nil {
		t.Fatalf("Set sudo: %v", err)
	}
	updated, err = Set(updated, []string{"box", "note"}, `"short"`)
	if err != nil {
		t.Fatalf("Set note: %v", err)
	}

	var decoded struct {
		Box struct {
			Note  string `toml:"note"`
			Raw   string `toml:"raw"`
			Ports []int  `toml:"ports"`
			Sudo  bool   `toml:"sudo"`
		} `toml:"box"`
		MCP struct {
			Servers []struct {
				Name    string   `toml:"name"`
				Inmates []string `toml:"inmates"`
			} `toml:"servers"`
		} `toml:"mcp"`
		Egress struct {
			Hosts []string `toml:"hosts"`
		} `toml:"egress"`
	}
	if _, err := toml.Decode(updated, &decoded); err != nil {
		t.Fatalf("toml.Decode: %v\n%s", err, updated)
	}
	if decoded.Box.Note != "short" {
		t.Fatalf("note = %q, want short", decoded.Box.Note)
	}
	if !slices.Equal(decoded.Box.Ports, []int{3000, 5173}) {
		t.Fatalf("ports = %v", decoded.Box.Ports)
	}
	if !decoded.Box.Sudo {
		t.Fatalf("sudo = false, want true")
	}
	if !strings.Contains(updated, "# web") || !strings.Contains(updated, "# default") {
		t.Fatalf("comments dropped:\n%s", updated)
	}
	if len(decoded.MCP.Servers) != 1 || decoded.MCP.Servers[0].Name != "docs" {
		t.Fatalf("mcp servers altered: %+v", decoded.MCP.Servers)
	}
}

func TestSetAndAppendDottedKeyTables(t *testing.T) {
	t.Run("root dotted keys update existing and insert sibling", func(t *testing.T) {
		src := `# Dotted style
box.cpus = 4
box.ports = [3000] # web

egress.hosts = ["api.example.com"]
`
		updated, err := Set(src, []string{"box", "ports"}, FormatIntArray([]int{3000, 8080}))
		if err != nil {
			t.Fatalf("Set ports: %v", err)
		}
		updated, err = Set(updated, []string{"box", "sudo"}, "true")
		if err != nil {
			t.Fatalf("Set sudo: %v", err)
		}
		updated, err = AppendStringArray(updated, []string{"egress", "hosts"}, []string{"docs.rs"})
		if err != nil {
			t.Fatalf("AppendStringArray: %v", err)
		}

		var decoded struct {
			Box struct {
				CPUs  int   `toml:"cpus"`
				Ports []int `toml:"ports"`
				Sudo  bool  `toml:"sudo"`
			} `toml:"box"`
			Egress struct {
				Hosts []string `toml:"hosts"`
			} `toml:"egress"`
		}
		if _, err := toml.Decode(updated, &decoded); err != nil {
			t.Fatalf("toml.Decode: %v\n%s", err, updated)
		}
		if decoded.Box.CPUs != 4 || !slices.Equal(decoded.Box.Ports, []int{3000, 8080}) || !decoded.Box.Sudo {
			t.Fatalf("box = %+v", decoded.Box)
		}
		if !slices.Equal(decoded.Egress.Hosts, []string{"api.example.com", "docs.rs"}) {
			t.Fatalf("hosts = %v", decoded.Egress.Hosts)
		}
		if !strings.Contains(updated, "# web") {
			t.Fatalf("inline comment dropped:\n%s", updated)
		}
		if strings.Contains(updated, "[box]") {
			t.Fatalf("must not emit [box] header when box is a dotted-key table:\n%s", updated)
		}
	})

	t.Run("nested dotted keys inside a table", func(t *testing.T) {
		src := `[inmates]
claude.marketplaces = ["m1"]
`
		updated, err := SetStringArray(src, []string{"inmates", "claude", "plugins"}, []string{"p1"})
		if err != nil {
			t.Fatalf("SetStringArray: %v", err)
		}
		var decoded struct {
			Inmates map[string]struct {
				Marketplaces []string `toml:"marketplaces"`
				Plugins      []string `toml:"plugins"`
			} `toml:"inmates"`
		}
		if _, err := toml.Decode(updated, &decoded); err != nil {
			t.Fatalf("toml.Decode: %v\n%s", err, updated)
		}
		if !slices.Equal(decoded.Inmates["claude"].Marketplaces, []string{"m1"}) ||
			!slices.Equal(decoded.Inmates["claude"].Plugins, []string{"p1"}) {
			t.Fatalf("inmates = %+v", decoded.Inmates)
		}
	})

	t.Run("quoted table header and quoted keys", func(t *testing.T) {
		src := `["egress"]
'hosts' = ['a.com']
`
		updated, err := AppendStringArray(src, []string{"egress", "hosts"}, []string{"b.com"})
		if err != nil {
			t.Fatalf("AppendStringArray: %v", err)
		}
		updated, removed, err := RemoveStringArray(updated, []string{"egress", "hosts"}, []string{"a.com"}, nil)
		if err != nil || !removed {
			t.Fatalf("RemoveStringArray: removed=%v err=%v", removed, err)
		}
		var decoded struct {
			Egress struct {
				Hosts []string `toml:"hosts"`
			} `toml:"egress"`
		}
		if _, err := toml.Decode(updated, &decoded); err != nil {
			t.Fatalf("toml.Decode: %v\n%s", err, updated)
		}
		if !slices.Equal(decoded.Egress.Hosts, []string{"b.com"}) {
			t.Fatalf("hosts = %v", decoded.Egress.Hosts)
		}
	})
}

func TestArrayOfTablesEndsPrecedingSection(t *testing.T) {
	src := `[prison]
# comment

[[mcp.servers]]
name = "helper"
inmates = ["codex"]
`
	updated, err := SetStringArray(src, []string{"prison", "inmates"}, []string{"claude"})
	if err != nil {
		t.Fatalf("SetStringArray: %v", err)
	}
	var decoded struct {
		Prison struct {
			Inmates []string `toml:"inmates"`
		} `toml:"prison"`
		MCP struct {
			Servers []struct {
				Name    string   `toml:"name"`
				Inmates []string `toml:"inmates"`
			} `toml:"servers"`
		} `toml:"mcp"`
	}
	if _, err := toml.Decode(updated, &decoded); err != nil {
		t.Fatalf("toml.Decode: %v\n%s", err, updated)
	}
	if !slices.Equal(decoded.Prison.Inmates, []string{"claude"}) {
		t.Fatalf("prison.inmates = %v, want [claude]\n%s", decoded.Prison.Inmates, updated)
	}
	if len(decoded.MCP.Servers) != 1 || !slices.Equal(decoded.MCP.Servers[0].Inmates, []string{"codex"}) {
		t.Fatalf("mcp.servers altered: %+v\n%s", decoded.MCP.Servers, updated)
	}
}

func TestInlineTableEdits(t *testing.T) {
	src := `prison = { inmates = ["claude"] }
box = { cpus = 4 }
`
	updated, err := SetStringArray(src, []string{"prison", "inmates"}, []string{"claude", "codex"})
	if err != nil {
		t.Fatalf("SetStringArray: %v", err)
	}
	updated, err = Set(updated, []string{"box", "sudo"}, "true")
	if err != nil {
		t.Fatalf("Set box.sudo: %v", err)
	}
	var decoded struct {
		Prison struct {
			Inmates []string `toml:"inmates"`
		} `toml:"prison"`
		Box struct {
			CPUs int  `toml:"cpus"`
			Sudo bool `toml:"sudo"`
		} `toml:"box"`
	}
	if _, err := toml.Decode(updated, &decoded); err != nil {
		t.Fatalf("toml.Decode: %v\n%s", err, updated)
	}
	if !slices.Equal(decoded.Prison.Inmates, []string{"claude", "codex"}) {
		t.Fatalf("inmates = %v", decoded.Prison.Inmates)
	}
	if decoded.Box.CPUs != 4 || !decoded.Box.Sudo {
		t.Fatalf("box = %+v", decoded.Box)
	}
}

func TestMultilineArrayStringsAppendAndRemove(t *testing.T) {
	t.Run("remove multiline basic and literal string elements", func(t *testing.T) {
		src := `[egress]
hosts = [
  """
api.example.com""",
  '''
tmp.example.org''',
  """\
  remove.example.net\
  """,
  "docs.rs",
]
`
		updated, removed, err := RemoveStringArray(
			src,
			[]string{"egress", "hosts"},
			[]string{"tmp.example.org", "remove.example.net"},
			strings.ToLower,
		)
		if err != nil {
			t.Fatalf("RemoveStringArray: %v", err)
		}
		if !removed {
			t.Fatalf("removed = false, want true")
		}
		var decoded struct {
			Egress struct {
				Hosts []string `toml:"hosts"`
			} `toml:"egress"`
		}
		if _, err := toml.Decode(updated, &decoded); err != nil {
			t.Fatalf("toml.Decode: %v\n%s", err, updated)
		}
		if !slices.Equal(decoded.Egress.Hosts, []string{"api.example.com", "docs.rs"}) {
			t.Fatalf("hosts = %v\n%s", decoded.Egress.Hosts, updated)
		}
	})

	t.Run("append after multiline string without trailing comma", func(t *testing.T) {
		src := `[egress]
hosts = [
  """
api.example.com""" # keep comment
]
`
		updated, err := AppendStringArray(src, []string{"egress", "hosts"}, []string{"docs.rs"})
		if err != nil {
			t.Fatalf("AppendStringArray: %v", err)
		}
		if !strings.Contains(updated, "# keep comment") {
			t.Fatalf("comment lost:\n%s", updated)
		}
		var decoded struct {
			Egress struct {
				Hosts []string `toml:"hosts"`
			} `toml:"egress"`
		}
		if _, err := toml.Decode(updated, &decoded); err != nil {
			t.Fatalf("toml.Decode: %v\n%s", err, updated)
		}
		if !slices.Equal(decoded.Egress.Hosts, []string{"api.example.com", "docs.rs"}) {
			t.Fatalf("hosts = %v\n%s", decoded.Egress.Hosts, updated)
		}
	})

	t.Run("remove multiline string sharing closing line with kept element", func(t *testing.T) {
		src := `[egress]
hosts = [
  """
drop.example.com""", "keep.example.com",
]
`
		updated, removed, err := RemoveStringArray(
			src, []string{"egress", "hosts"}, []string{"drop.example.com"}, nil,
		)
		if err != nil || !removed {
			t.Fatalf("RemoveStringArray: removed=%v err=%v", removed, err)
		}
		var decoded struct {
			Egress struct {
				Hosts []string `toml:"hosts"`
			} `toml:"egress"`
		}
		if _, err := toml.Decode(updated, &decoded); err != nil {
			t.Fatalf("toml.Decode: %v\n%s", err, updated)
		}
		if !slices.Equal(decoded.Egress.Hosts, []string{"keep.example.com"}) {
			t.Fatalf("hosts = %v\n%s", decoded.Egress.Hosts, updated)
		}
	})

	t.Run("remove all elements preserves standalone comment line", func(t *testing.T) {
		src := `[egress]
hosts = [
  # keep this note
  "drop.example.com",
]
`
		updated, removed, err := RemoveStringArray(
			src, []string{"egress", "hosts"}, []string{"drop.example.com"}, nil,
		)
		if err != nil || !removed {
			t.Fatalf("RemoveStringArray: removed=%v err=%v", removed, err)
		}
		if !strings.Contains(updated, "# keep this note") {
			t.Fatalf("standalone comment lost:\n%s", updated)
		}
		var decoded struct {
			Egress struct {
				Hosts []string `toml:"hosts"`
			} `toml:"egress"`
		}
		if _, err := toml.Decode(updated, &decoded); err != nil {
			t.Fatalf("toml.Decode: %v\n%s", err, updated)
		}
		if len(decoded.Egress.Hosts) != 0 {
			t.Fatalf("hosts = %v, want empty", decoded.Egress.Hosts)
		}
	})
}

func TestApplySpansRejectsOverlappingReplacements(t *testing.T) {
	_, err := ApplySpans("abcdef", []Span{
		{Start: 1, End: 4, Replacement: "X"},
		{Start: 3, End: 5, Replacement: "Y"},
	})
	if err == nil {
		t.Fatalf("expected error for overlapping non-empty replacements")
	}
}

func TestQuoteTOMLStringControlCharacters(t *testing.T) {
	want := []string{
		"bell\a",
		"vtab\v",
		"nul\x00esc\x1bdel\x7f",
		"mix\b\t\n\f\r\"\\café",
	}
	updated, err := SetStringArray("", []string{"box", "values"}, want)
	if err != nil {
		t.Fatalf("SetStringArray: %v", err)
	}
	if strings.Contains(updated, `\a`) || strings.Contains(updated, `\v`) ||
		strings.Contains(updated, `\x`) {
		t.Fatalf("output uses invalid TOML escapes:\n%s", updated)
	}
	var decoded struct {
		Box struct {
			Values []string `toml:"values"`
		} `toml:"box"`
	}
	if _, err := toml.Decode(updated, &decoded); err != nil {
		t.Fatalf("toml.Decode: %v\n%s", err, updated)
	}
	if !slices.Equal(decoded.Box.Values, want) {
		t.Fatalf("values = %q, want %q", decoded.Box.Values, want)
	}
}

func TestParserRejectsMalformedStringsAndScalars(t *testing.T) {
	invalid := []struct {
		name string
		src  string
	}{
		{"escaped LF in basic string", "a = \"foo\\\nbar\"\n"},
		{"escaped CR in basic string", "a = \"foo\\\r\nbar\"\n"},
		{"bare CR after multiline backslash", "\"\"\"\\\n\r\"\"\""},
		{"two assignments on one line", "a = 1 b = 2\n"},
		{"repeated equals", "a = = 1\n"},
		{"missing comma in array", "a = [1 \"bad\"]\n"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseDocument(tc.src); err == nil {
				t.Fatalf("parseDocument(%q) = nil error, want error", tc.src)
			}
		})
	}
}

func TestAppendMultilineArrayClosingBracketOnLastElementLine(t *testing.T) {
	src := "[egress]\nhosts = [\n  \"a.com\"]\n"
	updated, err := AppendStringArray(src, []string{"egress", "hosts"}, []string{"b.com"})
	if err != nil {
		t.Fatalf("AppendStringArray: %v", err)
	}
	var decoded struct {
		Egress struct {
			Hosts []string `toml:"hosts"`
		} `toml:"egress"`
	}
	if _, err := toml.Decode(updated, &decoded); err != nil {
		t.Fatalf("toml.Decode: %v\n%s", err, updated)
	}
	if !slices.Equal(decoded.Egress.Hosts, []string{"a.com", "b.com"}) {
		t.Fatalf("hosts = %v\n%s", decoded.Egress.Hosts, updated)
	}
}

func TestRemoveStringArrayKeptCommaOnNextLineAndEmptyString(t *testing.T) {
	t.Run("preserves kept comma when removing two elements on next line", func(t *testing.T) {
		src := `[egress]
hosts = [
  "a.com" # keep
  , "b.com", "c.com",
  "d.com",
]
`
		updated, removed, err := RemoveStringArray(
			src, []string{"egress", "hosts"}, []string{"b.com", "c.com"}, nil,
		)
		if err != nil || !removed {
			t.Fatalf("RemoveStringArray: removed=%v err=%v", removed, err)
		}
		var decoded struct {
			Egress struct {
				Hosts []string `toml:"hosts"`
			} `toml:"egress"`
		}
		if _, err := toml.Decode(updated, &decoded); err != nil {
			t.Fatalf("toml.Decode: %v\n%s", err, updated)
		}
		if !slices.Equal(decoded.Egress.Hosts, []string{"a.com", "d.com"}) {
			t.Fatalf("hosts = %v\n%s", decoded.Egress.Hosts, updated)
		}
	})

	t.Run("removes empty string element", func(t *testing.T) {
		src := "[egress]\nhosts = [\"\", \"a.com\"]\n"
		updated, removed, err := RemoveStringArray(
			src, []string{"egress", "hosts"}, []string{""}, nil,
		)
		if err != nil || !removed {
			t.Fatalf("RemoveStringArray: removed=%v err=%v", removed, err)
		}
		var decoded struct {
			Egress struct {
				Hosts []string `toml:"hosts"`
			} `toml:"egress"`
		}
		if _, err := toml.Decode(updated, &decoded); err != nil {
			t.Fatalf("toml.Decode: %v\n%s", err, updated)
		}
		if !slices.Equal(decoded.Egress.Hosts, []string{"a.com"}) {
			t.Fatalf("hosts = %v", decoded.Egress.Hosts)
		}
	})
}

func TestAncestorInlineTablesAndNonTableErrors(t *testing.T) {
	t.Run("dotted key inside ancestor inline table", func(t *testing.T) {
		src := "inmates = { claude.plugins = [\"p1\"] }\n"
		updated, err := SetStringArray(
			src, []string{"inmates", "claude", "marketplaces"}, []string{"m1"},
		)
		if err != nil {
			t.Fatalf("SetStringArray: %v", err)
		}
		var decoded struct {
			Inmates map[string]struct {
				Plugins      []string `toml:"plugins"`
				Marketplaces []string `toml:"marketplaces"`
			} `toml:"inmates"`
		}
		if _, err := toml.Decode(updated, &decoded); err != nil {
			t.Fatalf("toml.Decode: %v\n%s", err, updated)
		}
		if !slices.Equal(decoded.Inmates["claude"].Marketplaces, []string{"m1"}) {
			t.Fatalf("inmates = %+v\n%s", decoded.Inmates, updated)
		}
	})

	t.Run("empty ancestor inline table", func(t *testing.T) {
		src := "inmates = {}\n"
		updated, err := SetStringArray(
			src, []string{"inmates", "claude", "plugins"}, []string{"p1"},
		)
		if err != nil {
			t.Fatalf("SetStringArray: %v", err)
		}
		var decoded struct {
			Inmates map[string]struct {
				Plugins []string `toml:"plugins"`
			} `toml:"inmates"`
		}
		if _, err := toml.Decode(updated, &decoded); err != nil {
			t.Fatalf("toml.Decode: %v\n%s", err, updated)
		}
		if !slices.Equal(decoded.Inmates["claude"].Plugins, []string{"p1"}) {
			t.Fatalf("inmates = %+v\n%s", decoded.Inmates, updated)
		}
	})

	t.Run("non-table ancestor returns error", func(t *testing.T) {
		src := "box = \"invalid\"\n"
		if _, err := Set(src, []string{"box", "sudo"}, "true"); err == nil {
			t.Fatalf("expected error when ancestor is not a table")
		}
	})
}

func TestInsertIntoSectionKeepsFollowingHeaderComments(t *testing.T) {
	t.Run("section with entries", func(t *testing.T) {
		src := `[box]
cpus = 4

# Egress settings
[egress]
hosts = ["a.com"]
`
		updated, err := Set(src, []string{"box", "sudo"}, "true")
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		want := `[box]
cpus = 4
sudo = true

# Egress settings
[egress]
hosts = ["a.com"]
`
		if updated != want {
			t.Fatalf("got:\n%s\nwant:\n%s", updated, want)
		}
	})

	t.Run("empty section before commented header", func(t *testing.T) {
		src := `[prison]

# MCP servers
[[mcp.servers]]
name = "docs"
`
		updated, err := SetStringArray(src, []string{"prison", "inmates"}, []string{"claude"})
		if err != nil {
			t.Fatalf("SetStringArray: %v", err)
		}
		want := `[prison]
inmates = ["claude"]

# MCP servers
[[mcp.servers]]
name = "docs"
`
		if updated != want {
			t.Fatalf("got:\n%s\nwant:\n%s", updated, want)
		}
	})

	t.Run("append section on CRLF blank ending avoids extra blank line", func(t *testing.T) {
		src := "[box]\r\ncpus = 4\r\n\r\n"
		updated, err := Set(src, []string{"egress", "hosts"}, `["a.com"]`)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		if strings.Contains(updated, "\r\n\r\n\n") {
			t.Fatalf("inserted extra blank line:\n%q", updated)
		}
	})
}

func TestArrayOfTablesWriteConflicts(t *testing.T) {
	src := `[[mcp.servers]]
name = "docs"
[mcp.servers.env]
hosts = ["a.com"]
`
	cases := []struct {
		name string
		run  func() error
	}{
		{
			name: "Set child key inside array of tables",
			run: func() error {
				_, err := Set(src, []string{"mcp", "servers", "url"}, `"https://x"`)
				return err
			},
		},
		{
			name: "Set nested subtable key inside array of tables",
			run: func() error {
				_, err := Set(src, []string{"mcp", "servers", "headers", "auth"}, `"x"`)
				return err
			},
		},
		{
			name: "Set array of tables path directly",
			run: func() error {
				_, err := Set(src, []string{"mcp", "servers"}, `"bad"`)
				return err
			},
		},
		{
			name: "Set super-table path to scalar",
			run: func() error {
				_, err := Set(src, []string{"mcp"}, `"bad"`)
				return err
			},
		},
		{
			name: "SetStringArray inside array of tables",
			run: func() error {
				_, err := SetStringArray(src, []string{"mcp", "servers", "inmates"}, []string{"claude"})
				return err
			},
		},
		{
			name: "AppendStringArray inside array of tables subtable",
			run: func() error {
				_, err := AppendStringArray(src, []string{"mcp", "servers", "env", "hosts"}, []string{"b.com"})
				return err
			},
		},
		{
			name: "RemoveStringArray inside array of tables subtable",
			run: func() error {
				_, _, err := RemoveStringArray(src, []string{"mcp", "servers", "env", "hosts"}, []string{"a.com"}, nil)
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(); err == nil {
				t.Fatalf("%s = nil error, want error", tc.name)
			}
		})
	}

	// Sibling key under the super-table remains valid TOML.
	updated, err := Set(src, []string{"mcp", "enabled"}, "true")
	if err != nil {
		t.Fatalf("Set sibling under super-table: %v", err)
	}
	var decoded struct {
		MCP struct {
			Enabled bool `toml:"enabled"`
			Servers []struct {
				Name string `toml:"name"`
			} `toml:"servers"`
		} `toml:"mcp"`
	}
	if _, err := toml.Decode(updated, &decoded); err != nil {
		t.Fatalf("toml.Decode: %v\n%s", err, updated)
	}
	if !decoded.MCP.Enabled || len(decoded.MCP.Servers) != 1 {
		t.Fatalf("decoded = %+v\n%s", decoded, updated)
	}
}
