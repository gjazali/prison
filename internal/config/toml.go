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

// tableSchema maps table names to accepted keys. A nil key list allows
// any key in that table.
type tableSchema map[string][]string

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
	if err := refuseUnknown(filepath.Base(path), schema, metadata); err != nil {
		return unusable(path, err)
	}
	return nil
}

func refuseUnknown(
	fileName string, schema tableSchema, metadata toml.MetaData) error {
	for _, key := range metadata.Keys() {
		if len(key) == 1 && metadata.Type(key...) != "Hash" {
			tables := listNames(topLevelTables(schema))
			if _, known := schema[key[0]]; known {
				return fmt.Errorf("key %q must be inside a table. %s accepts "+
					"the tables %s", key[0], fileName, tables)
			}
			return fmt.Errorf("unknown key %q outside a table. %s accepts "+
				"the tables %s", key[0], fileName, tables)
		}
	}
	for _, key := range metadata.Undecoded() {
		accepted, known := schema[key[0]]
		if !known {
			tables := listNames(topLevelTables(schema))
			if metadata.Type(key...) != "Hash" {
				return fmt.Errorf("unknown key %q outside a table. %s accepts "+
					"the tables %s", key[0], fileName, tables)
			}
			return fmt.Errorf("unknown table [%s]. %s accepts %s",
				key[0], fileName, tables)
		}
		if len(key) >= 3 {
			if nested, ok := schema[key[0]+"."+key[1]]; ok && nested != nil {
				return fmt.Errorf("unknown key %q in [[%s.%s]]. It accepts %s",
					key[2], key[0], key[1], listNames(nested))
			}
			if nested, ok := schema[key[0]+".*"]; ok && nested != nil {
				return fmt.Errorf("unknown key %q in [%s.%s]. It accepts %s",
					key[2], key[0], key[1], listNames(nested))
			}
		}
		if accepted == nil || len(key) < 2 {
			continue
		}
		return fmt.Errorf("unknown key %q in [%s]. It accepts %s",
			key[1], key[0], listNames(accepted))
	}
	return nil
}

func topLevelTables(schema tableSchema) []string {
	var names []string
	for name := range schema {
		if !strings.Contains(name, ".") {
			names = append(names, name)
		}
	}
	return names
}

func listNames(names []string) string {
	return strings.Join(slices.Sorted(slices.Values(names)), ", ")
}

// RefuseUnknownTOMLKeys reports the first sorted undecoded key against
// acceptedKeys, formatting table scopes using arrayTables and rootName.
func RefuseUnknownTOMLKeys(
	undecoded []toml.Key,
	acceptedKeys map[string][]string,
	arrayTables map[string]bool,
	rootName string,
) error {
	if len(undecoded) == 0 {
		return nil
	}
	dotted := make([]string, 0, len(undecoded))
	for _, key := range undecoded {
		dotted = append(dotted, key.String())
	}
	slices.Sort(dotted)
	first := dotted[0]
	isTable := false
	for _, other := range dotted[1:] {
		if strings.HasPrefix(other, first+".") {
			isTable = true
			break
		}
	}
	tableLabel := func(prefix string) string {
		if prefix == "" {
			return rootName
		}
		if arrayTables[prefix] {
			return "[[" + prefix + "]]"
		}
		return "[" + prefix + "]"
	}
	parts := strings.Split(first, ".")
	for depth := len(parts) - 1; depth >= 0; depth-- {
		prefix := strings.Join(parts[:depth], ".")
		accepted, known := acceptedKeys[prefix]
		if !known {
			continue
		}
		listed := strings.Join(accepted, ", ")
		scope := tableLabel(prefix)
		if isTable || depth < len(parts)-1 {
			unknown := tableLabel(strings.Join(parts[:depth+1], "."))
			if scope != "" {
				return fmt.Errorf("unknown table %s in %s. Use one of %s",
					unknown, scope, listed)
			}
			return fmt.Errorf("unknown table %s. Use one of %s", unknown, listed)
		}
		if scope != "" {
			return fmt.Errorf("unknown key %q in %s. Use one of %s",
				parts[depth], scope, listed)
		}
		return fmt.Errorf("unknown key %q. Use one of %s", parts[depth], listed)
	}
	if rootName != "" {
		return fmt.Errorf("unknown key %q in %s", first, rootName)
	}
	return fmt.Errorf("unknown key %q", first)
}
