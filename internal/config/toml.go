package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// tableSchema describes accepted keys per table path. A `nil` slice allows any
// direct key inside that table.
type tableSchema struct {
	accepted    map[string][]string
	arrayTables map[string]bool
}

func unusable(path string, problem error) error {
	return fmt.Errorf(
		"%s is not valid: %w. Fix it or delete it to use the defaults",
		path, problem)
}

func decodeFile(path string, target any, schema tableSchema) (bool, error) {
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, unusable(path, fmt.Errorf("cannot read it: %w", err))
	}
	return true, decodeText(path, text, target, schema)
}

func decodeText(
	path string, text []byte, target any, schema tableSchema) error {
	metadata, err := toml.Decode(string(text), target)
	if err != nil {
		return unusable(path, err)
	}
	fileName := filepath.Base(path)
	if err := refuseTopLevelScalars(fileName, schema.accepted[""], metadata); err != nil {
		return unusable(path, err)
	}
	if err := RefuseUnknownTOMLKeys(
		metadata, schema.accepted, schema.arrayTables, fileName); err != nil {
		return unusable(path, err)
	}
	return nil
}

func refuseTopLevelScalars(
	fileName string, topTables []string, metadata toml.MetaData) error {
	var topKeys []string
	for _, key := range metadata.Keys() {
		if len(key) == 1 && !isTOMLTableType(metadata.Type(key...)) {
			topKeys = append(topKeys, key[0])
		}
	}
	if len(topKeys) == 0 {
		return nil
	}
	slices.Sort(topKeys)
	first := topKeys[0]
	tables := listNames(topTables)
	if slices.Contains(topTables, first) {
		return fmt.Errorf("key %q must be inside a table. %s accepts "+
			"the tables %s", first, fileName, tables)
	}
	return fmt.Errorf("unknown key %q outside a table. %s accepts "+
		"the tables %s", first, fileName, tables)
}

func isTOMLTableType(typ string) bool {
	return typ == "Hash" || typ == "ArrayHash"
}

func listNames(names []string) string {
	return strings.Join(slices.Sorted(slices.Values(names)), ", ")
}

// RefuseUnknownTOMLKeys reports the first sorted undecoded key against
// `acceptedKeys`. It formats table scopes with `arrayTables` and `rootName`,
// and matches `<parent>.*` against any child table under `<parent>`.
func RefuseUnknownTOMLKeys(
	metadata toml.MetaData,
	acceptedKeys map[string][]string,
	arrayTables map[string]bool,
	rootName string,
) error {
	undecoded := metadata.Undecoded()
	if len(undecoded) == 0 {
		return nil
	}
	sorted := slices.Clone(undecoded)
	slices.SortFunc(sorted, func(a, b toml.Key) int {
		return strings.Compare(a.String(), b.String())
	})
	tableLabel := func(prefix string) string {
		if prefix == "" {
			return rootName
		}
		if arrayTables[prefix] {
			return "[[" + prefix + "]]"
		}
		return "[" + prefix + "]"
	}
	lookupAccepted := func(parts []string) ([]string, bool) {
		prefix := strings.Join(parts, ".")
		if accepted, known := acceptedKeys[prefix]; known {
			return accepted, true
		}
		if len(parts) >= 2 {
			wildcard := strings.Join(parts[:len(parts)-1], ".") + ".*"
			if accepted, known := acceptedKeys[wildcard]; known {
				return accepted, true
			}
		}
		return nil, false
	}
	for _, key := range sorted {
		first := key.String()
		isTable := isTOMLTableType(metadata.Type(key...))
		if !isTable {
			for _, other := range sorted {
				if len(other) > len(key) && slices.Equal(other[:len(key)], key) {
					isTable = true
					break
				}
			}
		}
		for depth := len(key) - 1; depth >= 0; depth-- {
			accepted, known := lookupAccepted(key[:depth])
			if !known {
				continue
			}
			if accepted == nil {
				break
			}
			listed := listNames(accepted)
			prefix := strings.Join(key[:depth], ".")
			scope := tableLabel(prefix)
			if isTable || depth < len(key)-1 {
				unknown := tableLabel(strings.Join(key[:depth+1], "."))
				if scope != "" {
					return fmt.Errorf("unknown table %s in %s. Use one of %s",
						unknown, scope, listed)
				}
				return fmt.Errorf("unknown table %s. Use one of %s",
					unknown, listed)
			}
			if scope != "" {
				return fmt.Errorf("unknown key %q in %s. Use one of %s",
					key[depth], scope, listed)
			}
			return fmt.Errorf("unknown key %q. Use one of %s",
				key[depth], listed)
		}
		if accepted, known := lookupAccepted(key[:len(key)-1]); known && accepted == nil {
			continue
		}
		if rootName != "" {
			return fmt.Errorf("unknown key %q in %s", first, rootName)
		}
		return fmt.Errorf("unknown key %q", first)
	}
	return nil
}
