package config

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"prison/internal/policy"
	"prison/internal/tomledit"
)

// ProjectPatch describes updates to apply to a project's `prison.toml`.
// Pointer fields replace the key when non-nil. Slice `Add*` fields append
// entries that are not present yet, and `Remove*` fields delete matching
// entries.
type ProjectPatch struct {
	Inmates           *[]string
	Ports             *[]int
	Sudo              *bool
	AddShadow         []string
	AddSetupCommands  []string
	AddIgnore         []string
	AddEgressHosts    []string
	RemoveEgressHosts []string
}

type patchApplyFunc func(
	text string, parsed *Project, patch ProjectPatch,
) (string, bool, error)

type projectPatchField struct {
	section string
	key     string
	render  func(ProjectPatch) (string, bool)
	apply   patchApplyFunc
}

var projectPatchFields = []projectPatchField{
	replaceStringArrayField(
		"prison", "inmates",
		func(p ProjectPatch) *[]string { return p.Inmates },
		func(c *Project) *[]string { return c.Prison.Inmates },
	),
	replaceIntArrayField(
		"box", "ports",
		func(p ProjectPatch) *[]int { return p.Ports },
		func(c *Project) *[]int { return c.Box.Ports },
	),
	replaceBoolField(
		"box", "sudo",
		func(p ProjectPatch) *bool { return p.Sudo },
		func(c *Project) *bool { return c.Box.Sudo },
	),
	stringSetField(
		"box", "shadow",
		func(p ProjectPatch) []string { return p.AddShadow },
		nil,
		func(c *Project) []string { return c.Box.Shadow },
		canonicalShadowKey,
	),
	stringSetField(
		"setup", "commands",
		func(p ProjectPatch) []string { return p.AddSetupCommands },
		nil,
		func(c *Project) []string { return c.Setup.Commands },
		nil,
	),
	stringSetField(
		"checkpoint", "ignore",
		func(p ProjectPatch) []string { return p.AddIgnore },
		nil,
		func(c *Project) []string { return c.Checkpoint.Ignore },
		nil,
	),
	stringSetField(
		"egress", "hosts",
		func(p ProjectPatch) []string { return p.AddEgressHosts },
		func(p ProjectPatch) []string { return p.RemoveEgressHosts },
		func(c *Project) []string { return c.Egress.Hosts },
		canonicalEgressKey,
	),
}

// ApplyProjectPatch updates `existing` (or renders a new `prison.toml` when
// `existing` is empty) while preserving unrelated keys and comments. It runs
// `LoadProject` to make sure that the result is valid.
func ApplyProjectPatch(
	existing []byte, patch ProjectPatch,
) ([]byte, bool, error) {
	if len(strings.TrimSpace(string(existing))) == 0 {
		rendered := renderNewProjectConfig(patch)
		if rendered == "" {
			return existing, false, nil
		}
		if _, err := LoadProject("prison.toml", []byte(rendered)); err != nil {
			return nil, false, fmt.Errorf(
				"generated prison.toml is not valid: %w", err)
		}
		return []byte(rendered), true, nil
	}

	parsed, err := LoadProject("prison.toml", existing)
	if err != nil {
		return nil, false, err
	}

	text := string(existing)
	changed := false
	for _, field := range projectPatchFields {
		updated, fieldChanged, err := field.apply(text, parsed, patch)
		if err != nil {
			return nil, false, fmt.Errorf("cannot update [%s] %s: %w",
				field.section, field.key, err)
		}
		if fieldChanged {
			text = updated
			changed = true
		}
	}

	if !changed {
		return existing, false, nil
	}
	if _, err := LoadProject("prison.toml", []byte(text)); err != nil {
		return nil, false, fmt.Errorf(
			"updated prison.toml is not valid: %w", err)
	}
	return []byte(text), true, nil
}

func renderNewProjectConfig(patch ProjectPatch) string {
	var sectionOrder []string
	linesBySection := map[string][]string{}
	for _, field := range projectPatchFields {
		formatted, ok := field.render(patch)
		if !ok {
			continue
		}
		if _, exists := linesBySection[field.section]; !exists {
			sectionOrder = append(sectionOrder, field.section)
		}
		linesBySection[field.section] = append(
			linesBySection[field.section],
			field.key+" = "+formatted,
		)
	}
	if len(sectionOrder) == 0 {
		return ""
	}
	sections := make([]string, 0, len(sectionOrder))
	for _, name := range sectionOrder {
		sections = append(sections,
			"["+name+"]\n"+strings.Join(linesBySection[name], "\n"))
	}
	return strings.Join(sections, "\n\n") + "\n"
}

func replaceStringArrayField(
	section, key string,
	fromPatch func(ProjectPatch) *[]string,
	fromParsed func(*Project) *[]string,
) projectPatchField {
	path := []string{section, key}
	return projectPatchField{
		section: section,
		key:     key,
		render: func(patch ProjectPatch) (string, bool) {
			values := fromPatch(patch)
			if values == nil {
				return "", false
			}
			return tomledit.FormatStringArray(dedupeStrings(*values)), true
		},
		apply: func(
			text string, parsed *Project, patch ProjectPatch,
		) (string, bool, error) {
			values := fromPatch(patch)
			if values == nil {
				return text, false, nil
			}
			want := dedupeStrings(*values)
			current := fromParsed(parsed)
			if current != nil && slices.Equal(*current, want) {
				return text, false, nil
			}
			updated, err := tomledit.SetStringArray(text, path, want)
			return updated, err == nil, err
		},
	}
}

func replaceIntArrayField(
	section, key string,
	fromPatch func(ProjectPatch) *[]int,
	fromParsed func(*Project) *[]int,
) projectPatchField {
	path := []string{section, key}
	return projectPatchField{
		section: section,
		key:     key,
		render: func(patch ProjectPatch) (string, bool) {
			values := fromPatch(patch)
			if values == nil {
				return "", false
			}
			return tomledit.FormatIntArray(dedupeInts(*values)), true
		},
		apply: func(
			text string, parsed *Project, patch ProjectPatch,
		) (string, bool, error) {
			values := fromPatch(patch)
			if values == nil {
				return text, false, nil
			}
			want := dedupeInts(*values)
			current := fromParsed(parsed)
			if current != nil && slices.Equal(*current, want) {
				return text, false, nil
			}
			formatted := tomledit.FormatIntArray(want)
			updated, err := tomledit.Set(text, path, formatted)
			return updated, err == nil, err
		},
	}
}

func replaceBoolField(
	section, key string,
	fromPatch func(ProjectPatch) *bool,
	fromParsed func(*Project) *bool,
) projectPatchField {
	path := []string{section, key}
	return projectPatchField{
		section: section,
		key:     key,
		render: func(patch ProjectPatch) (string, bool) {
			value := fromPatch(patch)
			if value == nil {
				return "", false
			}
			return strconv.FormatBool(*value), true
		},
		apply: func(
			text string, parsed *Project, patch ProjectPatch,
		) (string, bool, error) {
			value := fromPatch(patch)
			if value == nil {
				return text, false, nil
			}
			current := fromParsed(parsed)
			if current != nil && *current == *value {
				return text, false, nil
			}
			updated, err := tomledit.Set(
				text, path, strconv.FormatBool(*value))
			return updated, err == nil, err
		},
	}
}

func stringSetField(
	section, key string,
	additions func(ProjectPatch) []string,
	removals func(ProjectPatch) []string,
	fromParsed func(*Project) []string,
	normalize func(string) string,
) projectPatchField {
	path := []string{section, key}
	return projectPatchField{
		section: section,
		key:     key,
		render: func(patch ProjectPatch) (string, bool) {
			var excluded []string
			if removals != nil {
				excluded = nonEmptyStrings(removals(patch))
			}
			values := missingStrings(additions(patch), excluded, normalize)
			if len(values) == 0 {
				return "", false
			}
			return tomledit.FormatStringArray(values), true
		},
		apply: func(
			text string, parsed *Project, patch ProjectPatch,
		) (string, bool, error) {
			changed := false
			var targets []string
			if removals != nil {
				targets = nonEmptyStrings(removals(patch))
			}
			existing := fromParsed(parsed)
			excluded := existing
			if len(targets) > 0 {
				excluded = make([]string, 0, len(existing)+len(targets))
				excluded = append(excluded, existing...)
				excluded = append(excluded, targets...)
			}
			missing := missingStrings(additions(patch), excluded, normalize)
			if len(missing) > 0 {
				updated, err := tomledit.AppendStringArray(text, path, missing)
				if err != nil {
					return "", false, err
				}
				text = updated
				changed = true
			}
			if len(targets) > 0 {
				updated, removed, err := tomledit.RemoveStringArray(
					text, path, targets, normalize)
				if err != nil {
					return "", false, err
				}
				if removed {
					text = updated
					changed = true
				}
			}
			return text, changed, nil
		},
	}
}

func nonEmptyStrings(values []string) []string {
	var result []string
	for _, value := range values {
		if value != "" {
			result = append(result, value)
		}
	}
	return result
}

func dedupeStrings(values []string) []string {
	return missingStrings(values, nil, nil)
}

func dedupeInts(values []int) []int {
	seen := make(map[int]bool, len(values))
	result := make([]int, 0, len(values))
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	return result
}

func missingStrings(
	proposed, existing []string, normalize func(string) string,
) []string {
	keyOf := func(value string) string {
		if normalize != nil {
			return normalize(value)
		}
		return value
	}
	seen := make(map[string]bool, len(existing))
	for _, value := range existing {
		seen[keyOf(value)] = true
	}
	var missing []string
	for _, value := range proposed {
		if value == "" {
			continue
		}
		key := keyOf(value)
		if seen[key] {
			continue
		}
		seen[key] = true
		missing = append(missing, value)
	}
	return missing
}

func canonicalShadowKey(value string) string {
	cleaned, err := ValidateRelativePath("box.shadow", value)
	if err != nil {
		return strings.TrimRight(strings.TrimSpace(value), "/")
	}
	return cleaned
}

func canonicalEgressKey(value string) string {
	pattern, err := policy.ParsePattern(value)
	if err != nil {
		return strings.TrimSpace(value)
	}
	return pattern.String()
}
