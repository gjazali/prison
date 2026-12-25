package checkpoint

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"prison/internal/textdiff"
)

func FilterChanges(changes Changes, paths []string) Changes {
	if len(paths) == 0 {
		return changes
	}
	var filtered Changes
	for _, entry := range changes.Added {
		if matchesAnyPath(entry.Path, paths) {
			filtered.Added = append(filtered.Added, entry)
		}
	}
	for _, entry := range changes.Removed {
		if matchesAnyPath(entry.Path, paths) {
			filtered.Removed = append(filtered.Removed, entry)
		}
	}
	for _, entry := range changes.Changed {
		if matchesAnyPath(entry.After.Path, paths) {
			filtered.Changed = append(filtered.Changed, entry)
		}
	}
	return filtered
}

func (store *Store) DiffTarget(wanted string) (string, error) {
	if wanted == "" {
		head, ok := store.Head()
		if ok {
			wanted = head
		} else {
			identifiers, err := store.identifiers()
			if err != nil {
				return "", err
			}
			if len(identifiers) == 0 {
				return "", errNoCheckpoints
			}
			wanted = identifiers[len(identifiers)-1]
		}
	}
	return store.Resolve(wanted)
}

func (store *Store) Diff(
	wanted string,
) (Changes, Manifest, Manifest, []Skipped, error) {
	identifier, err := store.DiffTarget(wanted)
	if err != nil {
		return Changes{}, nil, nil, nil, err
	}
	previous, err := store.Manifest(identifier)
	if err != nil {
		return Changes{}, nil, nil, nil, err
	}
	current, skipped, err := store.Scan()
	if err != nil {
		return Changes{}, nil, nil, nil, err
	}
	return Compare(previous, current), previous, current, skipped, nil
}

func (store *Store) DiffBetween(
	fromWanted, toWanted string,
) (string, string, Changes, Manifest, Manifest, error) {
	fromID, err := store.DiffTarget(fromWanted)
	if err != nil {
		return "", "", Changes{}, nil, nil, err
	}
	toID, err := store.Resolve(toWanted)
	if err != nil {
		return "", "", Changes{}, nil, nil, err
	}
	previous, err := store.Manifest(fromID)
	if err != nil {
		return "", "", Changes{}, nil, nil, err
	}
	target, err := store.Manifest(toID)
	if err != nil {
		return "", "", Changes{}, nil, nil, err
	}
	return fromID, toID, Compare(previous, target), previous, target, nil
}

func (store *Store) GitDiff(wanted string) ([]GitChange, error) {
	identifier, err := store.DiffTarget(wanted)
	if err != nil {
		return nil, err
	}
	metadata, err := store.Metadata(identifier)
	if err != nil {
		return nil, err
	}
	if metadata.Git == nil {
		return nil, nil
	}
	current, err := CaptureGitState(store.Project)
	if err != nil {
		return nil, err
	}
	return CompareGitState(metadata.Git, current), nil
}

func (store *Store) GitDiffBetween(
	fromWanted, toWanted string,
) ([]GitChange, error) {
	fromID, err := store.Resolve(fromWanted)
	if err != nil {
		return nil, err
	}
	toID, err := store.Resolve(toWanted)
	if err != nil {
		return nil, err
	}
	fromMeta, err := store.Metadata(fromID)
	if err != nil {
		return nil, err
	}
	toMeta, err := store.Metadata(toID)
	if err != nil {
		return nil, err
	}
	return CompareGitState(fromMeta.Git, toMeta.Git), nil
}

type lineWriter struct {
	destination io.Writer
	err         error
}

func (writer *lineWriter) line(format string, arguments ...any) {
	if writer.err != nil {
		return
	}
	_, writer.err = fmt.Fprintf(writer.destination, format+"\n", arguments...)
}

func readRegularFile(project *os.Root, relativePath string) ([]byte, error) {
	if project == nil {
		return nil, errors.New("no project root")
	}
	handle, err := openRegularFile(project, filepath.FromSlash(relativePath))
	if err != nil {
		return nil, err
	}
	defer handle.Close()
	return io.ReadAll(handle)
}

func textLines(data []byte) ([]string, bool) {
	if !IsText(data) {
		return nil, false
	}
	lines, _ := textdiff.Split(string(data))
	return lines, true
}

func projectText(project *os.Root, relativePath string) ([]string, bool) {
	data, err := readRegularFile(project, relativePath)
	if err != nil {
		return nil, false
	}
	return textLines(data)
}

func (store *Store) storedText(digest string) ([]string, bool) {
	data, err := store.Blob(digest)
	if err != nil {
		return nil, false
	}
	return textLines(data)
}
