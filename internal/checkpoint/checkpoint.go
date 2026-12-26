// Package checkpoint saves and restores snapshots of a project's
// working tree.
package checkpoint

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const sniffBytes = 8192

type Kind string

const (
	KindFile      Kind = "file"
	KindLink      Kind = "link"
	KindDirectory Kind = "dir"
)

type Entry struct {
	Kind   Kind
	Mode   os.FileMode
	Digest string
	Path   string
}

// Manifest lists the entries of one checkpoint, sorted by path.
type Manifest []Entry

func (manifest Manifest) Index() map[string]Entry {
	byPath := make(map[string]Entry, len(manifest))
	for _, entry := range manifest {
		byPath[entry.Path] = entry
	}
	return byPath
}

func (manifest Manifest) sortByPath() {
	slices.SortFunc(manifest, func(left, right Entry) int {
		return cmp.Compare(left.Path, right.Path)
	})
}

type Metadata struct {
	Time      time.Time
	Label     string
	Entries   int
	Automatic bool
	Git       *GitState
}

type metadataDocument struct {
	Time      string    `json:"time"`
	Label     string    `json:"label"`
	Entries   int       `json:"entries"`
	Automatic bool      `json:"automatic,omitempty"`
	Git       *GitState `json:"git,omitempty"`
}

// legacyMetadataTimeLayout is the time format of the old Python tool.
const legacyMetadataTimeLayout = "2006-01-02T15:04:05-0700"

func (metadata Metadata) document() metadataDocument {
	document := metadataDocument{
		Label:     metadata.Label,
		Entries:   metadata.Entries,
		Automatic: metadata.Automatic,
		Git:       metadata.Git.clone(),
	}
	if !metadata.Time.IsZero() {
		document.Time = metadata.Time.Format(time.RFC3339)
	}
	return document
}

func (document metadataDocument) metadata() Metadata {
	parsed := Metadata{
		Label:     document.Label,
		Entries:   document.Entries,
		Automatic: document.Automatic,
		Git:       document.Git.clone(),
	}
	for _, layout := range []string{time.RFC3339, legacyMetadataTimeLayout} {
		if moment, err := time.Parse(layout, document.Time); err == nil {
			parsed.Time = moment
			break
		}
	}
	return parsed
}

type Checkpoint struct {
	ID string
	Metadata
	Skipped  []Skipped
	Warnings []string
}

type ChangedEntry struct {
	Before Entry
	After  Entry
}

type Changes struct {
	Added   []Entry
	Removed []Entry
	Changed []ChangedEntry
}

func (changes Changes) Empty() bool {
	return changes.Count() == 0
}

func (changes Changes) Count() int {
	return len(changes.Added) + len(changes.Removed) + len(changes.Changed)
}

func Compare(previous, current Manifest) Changes {
	before := previous.Index()
	after := current.Index()
	var changes Changes
	for _, entry := range current {
		earlier, existed := before[entry.Path]
		switch {
		case !existed:
			changes.Added = append(changes.Added, entry)
		case earlier.Kind != entry.Kind ||
			earlier.Mode.Perm() != entry.Mode.Perm() ||
			earlier.Digest != entry.Digest:
			changes.Changed = append(changes.Changed,
				ChangedEntry{Before: earlier, After: entry})
		}
	}
	for _, entry := range previous {
		if _, survives := after[entry.Path]; !survives {
			changes.Removed = append(changes.Removed, entry)
		}
	}
	Manifest(changes.Added).sortByPath()
	Manifest(changes.Removed).sortByPath()
	slices.SortFunc(changes.Changed, func(left, right ChangedEntry) int {
		return cmp.Compare(left.After.Path, right.After.Path)
	})
	return changes
}

// IsText accepts a truncated character at the end because callers can
// pass only the first bytes of a file.
func IsText(data []byte) bool {
	probe := data
	if len(probe) > sniffBytes {
		probe = probe[:sniffBytes]
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return false
	}
	for back := 1; back <= min(3, len(data)); back++ {
		if utf8.RuneStart(data[len(data)-back]) {
			if !utf8.FullRune(data[len(data)-back:]) {
				data = data[:len(data)-back]
			}
			break
		}
	}
	return utf8.Valid(data)
}

func formatManifest(manifest Manifest) []byte {
	var builder strings.Builder
	for _, entry := range manifest {
		mode := 0
		if entry.Kind == KindFile {
			mode = int(entry.Mode.Perm())
		}
		fmt.Fprintf(&builder, "%s\t%d\t%s\t%s\n",
			entry.Kind, mode, entry.Digest, entry.Path)
	}
	return []byte(builder.String())
}

// parseManifest will fail on any bad line because restore will delete
// unlisted paths.
func parseManifest(data []byte) (Manifest, error) {
	manifest := Manifest{}
	for number, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 4)
		if len(fields) != 4 {
			return nil, fmt.Errorf("line %d is not valid", number+1)
		}
		mode, err := strconv.ParseUint(fields[1], 10, 32)
		kind := Kind(fields[0])
		digest := fields[2]
		entryPath := fields[3]
		if err != nil || !isValidManifestEntry(kind, digest, entryPath) {
			return nil, fmt.Errorf("line %d is not valid", number+1)
		}
		manifest = append(manifest, Entry{
			Kind:   kind,
			Mode:   os.FileMode(mode).Perm(),
			Digest: digest,
			Path:   entryPath,
		})
	}
	return manifest, nil
}

func isValidManifestEntry(kind Kind, digest, entryPath string) bool {
	if !isValidManifestPath(entryPath) {
		return false
	}
	switch kind {
	case KindDirectory:
		return digest == ""
	case KindFile, KindLink:
		return isValidBlobDigest(digest)
	default:
		return false
	}
}

func isValidManifestPath(entryPath string) bool {
	if !filepath.IsLocal(entryPath) || entryPath == "." ||
		strings.IndexByte(entryPath, 0) >= 0 {
		return false
	}
	return filepath.ToSlash(filepath.Clean(entryPath)) == entryPath
}
