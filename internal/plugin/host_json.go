package plugin

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type jsonOperationOutcome struct {
	written bool
	removed bool
	notes   []string
}

func runJSONOperation(
	source *hostSource, destination *os.Root, operation HostJSONOperation,
	placeholders Placeholders, mirror bool, mirrorPruned map[string]bool,
) (jsonOperationOutcome, error) {
	if err := requireInsideRelative(operation.To, "host.json.to"); err != nil {
		return jsonOperationOutcome{}, err
	}
	name := filepath.FromSlash(path.Clean(operation.To))
	document, outcome, done, err := loadJSONOperationDocument(
		source, destination, operation, name, mirror, mirrorPruned)
	if err != nil || done {
		return outcome, err
	}
	notes := outcome.notes
	for _, dotted := range operation.Remove {
		removeDotted(document, dotted)
	}
	replacer := placeholders.replacer()
	for _, dotted := range slices.Sorted(maps.Keys(operation.Set)) {
		notes = append(notes, setDotted(
			document, dotted, replacer.Replace(operation.Set[dotted]),
			operation.To)...)
	}
	for _, dotted := range slices.Sorted(maps.Keys(operation.Append)) {
		notes = append(notes, appendDotted(
			document, dotted, replacer.Replace(operation.Append[dotted]),
			operation.To)...)
	}
	if mirror && mirrorPruned != nil && mirrorPruned[operation.To] &&
		len(document) == 0 && len(operation.Set) == 0 &&
		len(operation.Append) == 0 {
		removed, err := removeInsideIfPresent(destination, name)
		if err != nil {
			return jsonOperationOutcome{notes: notes}, err
		}
		delete(mirrorPruned, operation.To)
		return jsonOperationOutcome{removed: removed, notes: notes}, nil
	}
	if err := writeJSONObject(destination, name, document); err != nil {
		return jsonOperationOutcome{notes: notes}, err
	}
	if mirrorPruned != nil &&
		(len(operation.Set) > 0 || len(operation.Append) > 0) {
		delete(mirrorPruned, operation.To)
	}
	return jsonOperationOutcome{written: true, notes: notes}, nil
}

func loadJSONOperationDocument(
	source *hostSource, destination *os.Root, operation HostJSONOperation,
	name string, mirror bool, mirrorPruned map[string]bool,
) (map[string]any, jsonOperationOutcome, bool, error) {
	var notes []string
	if operation.From == "" {
		document, found, readErr := readJSONObject(destination, name)
		if readErr != nil {
			return nil, jsonOperationOutcome{notes: notes}, true, fmt.Errorf(
				"cannot update %s: %w", operation.To, readErr)
		}
		if !found && len(operation.Set) == 0 && len(operation.Append) == 0 &&
			len(operation.Keep) == 0 {
			return nil, jsonOperationOutcome{notes: notes}, true, nil
		}
		if len(operation.Keep) > 0 {
			var dropped []string
			document, dropped = keepOnly(document, operation.Keep)
			if len(dropped) > 0 {
				notes = append(notes, fmt.Sprintf("%s: dropped %s",
					operation.To, strings.Join(dropped, ", ")))
			}
		}
		return document, jsonOperationOutcome{notes: notes}, false, nil
	}

	if err := requireInsideRelative(
		operation.From, "host.json.from"); err != nil {
		return nil, jsonOperationOutcome{notes: notes}, true, err
	}
	var sourceDoc map[string]any
	var sourceFound bool
	if source != nil && source.root != nil {
		fromName := filepath.FromSlash(path.Clean(operation.From))
		label := filepath.Join(source.baseDir, fromName)
		var readErr error
		sourceDoc, sourceFound, readErr = readJSONObjectLabeled(
			source.root, fromName, label)
		if readErr != nil {
			if errors.Is(readErr, errNotJSONObject) {
				notes = append(notes, fmt.Sprintf("ignored %v", readErr))
				return nil, jsonOperationOutcome{notes: notes}, true, nil
			}
			return nil, jsonOperationOutcome{notes: notes}, true, readErr
		}
	}
	if !sourceFound {
		if mirror {
			outcome, err := pruneMissingHostJSON(
				destination, operation, name, mirrorPruned, notes)
			return nil, outcome, true, err
		}
		return nil, jsonOperationOutcome{notes: notes}, true, nil
	}

	filtered := sourceDoc
	if len(operation.Keep) > 0 {
		var dropped []string
		filtered, dropped = keepOnly(sourceDoc, operation.Keep)
		if len(dropped) > 0 {
			notes = append(notes, fmt.Sprintf("%s: dropped %s",
				operation.To, strings.Join(dropped, ", ")))
		}
	}
	var document map[string]any
	if mirror && len(operation.Keep) == 0 {
		document = filtered
	} else {
		destDoc, _, destErr := readJSONObject(destination, name)
		if destErr != nil {
			return nil, jsonOperationOutcome{notes: notes}, true, fmt.Errorf(
				"cannot update %s: %w", operation.To, destErr)
		}
		document = destDoc
		if mirror && len(operation.Keep) > 0 {
			for _, key := range operation.Keep {
				if _, present := filtered[key]; !present {
					delete(document, key)
				}
			}
		}
		for key, value := range filtered {
			document[key] = value
		}
	}
	if mirrorPruned != nil {
		delete(mirrorPruned, operation.To)
	}
	return document, jsonOperationOutcome{notes: notes}, false, nil
}

func pruneMissingHostJSON(
	destination *os.Root, operation HostJSONOperation, name string,
	mirrorPruned map[string]bool, notes []string,
) (jsonOperationOutcome, error) {
	if len(operation.Keep) == 0 {
		removed, err := removeInsideIfPresent(destination, name)
		if err != nil {
			return jsonOperationOutcome{notes: notes}, err
		}
		return jsonOperationOutcome{removed: removed, notes: notes}, nil
	}
	destDoc, destFound, readErr := readJSONObject(destination, name)
	if readErr != nil {
		return jsonOperationOutcome{notes: notes}, fmt.Errorf(
			"cannot update %s: %w", operation.To, readErr)
	}
	if !destFound {
		return jsonOperationOutcome{notes: notes}, nil
	}
	changed := false
	for _, key := range operation.Keep {
		if _, present := destDoc[key]; present {
			delete(destDoc, key)
			changed = true
		}
	}
	if len(destDoc) == 0 {
		removed, err := removeInsideIfPresent(destination, name)
		if err != nil {
			return jsonOperationOutcome{notes: notes}, err
		}
		return jsonOperationOutcome{removed: removed, notes: notes}, nil
	}
	if mirrorPruned != nil {
		mirrorPruned[operation.To] = true
	}
	if changed {
		if err := writeJSONObject(destination, name, destDoc); err != nil {
			return jsonOperationOutcome{notes: notes}, err
		}
	}
	return jsonOperationOutcome{notes: notes}, nil
}

func keepOnly(
	document map[string]any, keep []string,
) (map[string]any, []string) {
	allowed := make(map[string]bool, len(keep))
	for _, key := range keep {
		allowed[key] = true
	}
	kept := make(map[string]any, len(keep))
	var dropped []string
	for key, value := range document {
		if allowed[key] {
			kept[key] = value
			continue
		}
		dropped = append(dropped, key)
	}
	slices.Sort(dropped)
	return kept, dropped
}

func setDotted(document map[string]any, dotted, value, name string) []string {
	segments := strings.Split(dotted, ".")
	container, notes := containerFor(
		document, segments[:len(segments)-1], dotted, name)
	container[segments[len(segments)-1]] = value
	return notes
}

func appendDotted(
	document map[string]any, dotted, value, name string,
) []string {
	segments := strings.Split(dotted, ".")
	container, notes := containerFor(
		document, segments[:len(segments)-1], dotted, name)
	last := segments[len(segments)-1]
	existing, isArray := container[last].([]any)
	if _, present := container[last]; present && !isArray {
		notes = append(notes, fmt.Sprintf(
			"%s: replaced %s because it was not a list", name, dotted))
	}
	for _, member := range existing {
		if text, ok := member.(string); ok && text == value {
			return notes
		}
	}
	container[last] = append(existing, value)
	return notes
}
