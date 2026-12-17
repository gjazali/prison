package plugin

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ShellQuote wraps value in POSIX single quotes so it can be interpolated
// safely into a `bash -lc` command inside the box.
func ShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// FormatMarketplaceCommand formats the inmate's marketplace command with a
// POSIX-quoted marketplace specifier.
func FormatMarketplaceCommand(inmate *Inmate, marketplace string) (string, error) {
	if inmate == nil || inmate.Plugins == nil || inmate.Plugins.MarketplaceCommand == "" {
		return "", fmt.Errorf("the %s inmate does not declare a marketplace command", inmateNameOrUnknown(inmate))
	}
	if err := requireLine(marketplace, "marketplace"); err != nil {
		return "", err
	}
	return strings.ReplaceAll(inmate.Plugins.MarketplaceCommand, "${marketplace}", ShellQuote(marketplace)), nil
}

// FormatPluginInstallCommand formats the inmate's plugin install command with
// a POSIX-quoted plugin specifier.
func FormatPluginInstallCommand(inmate *Inmate, pluginSpec string) (string, error) {
	if inmate == nil || inmate.Plugins == nil || inmate.Plugins.InstallCommand == "" {
		return "", fmt.Errorf("the %s inmate does not declare a plugin install command", inmateNameOrUnknown(inmate))
	}
	if err := requireLine(pluginSpec, "plugin"); err != nil {
		return "", err
	}
	return strings.ReplaceAll(inmate.Plugins.InstallCommand, "${plugin}", ShellQuote(pluginSpec)), nil
}

// ReconcileJSONPlugins updates an inmate's JSON-array plugin list inside
// `persistedHome`, removing stale entries from `previouslyManaged` and
// ensuring every entry in `desired` is present while preserving manually
// added entries.
func ReconcileJSONPlugins(
	inmate *Inmate, persistedHome string, desired []string, previouslyManaged []string,
) ([]string, error) {
	if inmate == nil || inmate.Plugins == nil || inmate.Plugins.JSONFile == "" {
		return nil, nil
	}
	if len(desired) == 0 && len(previouslyManaged) == 0 {
		return nil, nil
	}
	if err := os.MkdirAll(persistedHome, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", persistedHome, err)
	}
	destination, err := os.OpenRoot(persistedHome)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", persistedHome, err)
	}
	defer destination.Close()

	name := filepath.FromSlash(inmate.Plugins.JSONFile)
	document, found, err := readJSONObject(destination.ReadFile, name)
	if err != nil {
		return nil, fmt.Errorf("cannot update %s: %w", inmate.Plugins.JSONFile, err)
	}
	if !found && len(desired) == 0 {
		return nil, nil
	}

	prevSet := make(map[string]bool, len(previouslyManaged))
	for _, item := range previouslyManaged {
		prevSet[item] = true
	}

	segments := strings.Split(inmate.Plugins.JSONPath, ".")
	container, _ := containerFor(document, segments[:len(segments)-1], inmate.Plugins.JSONPath, inmate.Plugins.JSONFile)
	last := segments[len(segments)-1]

	var kept []any
	seen := map[string]bool{}
	if existing, ok := container[last].([]any); ok {
		for _, member := range existing {
			if text, isText := member.(string); isText {
				if prevSet[text] {
					continue
				}
				seen[text] = true
			}
			kept = append(kept, member)
		}
	}

	managed := make([]string, 0, len(desired))
	for _, entry := range desired {
		if err := requireLine(entry, "plugin"); err != nil {
			return nil, err
		}
		if !slices.Contains(managed, entry) {
			managed = append(managed, entry)
		}
		if !seen[entry] {
			seen[entry] = true
			kept = append(kept, entry)
		}
	}

	if len(kept) == 0 {
		delete(container, last)
	} else {
		container[last] = kept
	}

	if err := writeJSONObject(destination, name, document); err != nil {
		return nil, err
	}
	if len(managed) == 0 {
		return nil, nil
	}
	return managed, nil
}

func inmateNameOrUnknown(inmate *Inmate) string {
	if inmate == nil || inmate.Name == "" {
		return "unknown"
	}
	return inmate.Name
}
