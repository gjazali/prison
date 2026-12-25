package checkpoint

import (
	"io"
	"os"
	"path/filepath"

	"prison/internal/textdiff"
)

const unifiedContextLines = 3

const (
	gitModeFile       = "100644"
	gitModeExecutable = "100755"
	gitModeLink       = "120000"
)

type unifiedStatus int

const (
	unifiedAdded unifiedStatus = iota
	unifiedRemoved
	unifiedChanged
)

// unifiedSide lines keep their terminators so the diff can mark a missing
// final newline.
type unifiedSide struct {
	lines  []string
	text   bool
	digest string
	mode   string
}

func absentSide() unifiedSide {
	return unifiedSide{text: true}
}

func contentSide(data []byte, digest, mode string) unifiedSide {
	side := unifiedSide{digest: digest, mode: mode}
	if IsText(data) {
		side.text = true
		side.lines = textdiff.SplitLines(string(data))
	}
	return side
}

func gitMode(entry Entry) string {
	if entry.Kind == KindLink {
		return gitModeLink
	}
	if entry.Mode&0o111 != 0 {
		return gitModeExecutable
	}
	return gitModeFile
}

func abbreviateDigest(digest string) string {
	if digest == "" {
		return "0000000"
	}
	if len(digest) > 7 {
		return digest[:7]
	}
	return digest
}

func projectSide(project *os.Root, entry Entry) unifiedSide {
	relative := filepath.FromSlash(entry.Path)
	var data []byte
	var err error
	if entry.Kind == KindLink {
		var target string
		target, err = project.Readlink(relative)
		data = []byte(target)
	} else {
		data, err = readRegularFile(project, entry.Path)
	}
	if err != nil {
		return unifiedSide{digest: entry.Digest, mode: gitMode(entry)}
	}
	return contentSide(data, entry.Digest, gitMode(entry))
}

func (store *Store) storedSide(entry Entry) unifiedSide {
	data, err := store.Blob(entry.Digest)
	if err != nil {
		return unifiedSide{digest: entry.Digest, mode: gitMode(entry)}
	}
	return contentSide(data, entry.Digest, gitMode(entry))
}

// WriteUnifiedBetween writes only file diffs to `destination` so the stream
// stays a valid patch. Directory events and the summary go to `notes`.
func WriteUnifiedBetween(
	destination, notes io.Writer, store *Store,
	identifier, targetID string, changes Changes,
) error {
	var project *os.Root
	if targetID == "" {
		opened, err := store.openProject()
		if err != nil {
			return err
		}
		defer opened.Close()
		project = opened
	}

	out := &lineWriter{destination: destination}
	aside := &lineWriter{destination: notes}
	if targetID != "" {
		aside.line("%d path(s) changed between checkpoint %s and checkpoint %s",
			changes.Count(), identifier, targetID)
	} else {
		aside.line("%d path(s) changed since checkpoint %s",
			changes.Count(), identifier)
	}

	afterSide := func(entry Entry) unifiedSide {
		if targetID != "" {
			return store.storedSide(entry)
		}
		return projectSide(project, entry)
	}

	for _, entry := range changes.Added {
		if entry.Kind == KindDirectory {
			aside.line("directory added: %s", entry.Path)
			continue
		}
		out.unifiedFile(entry.Path, unifiedAdded,
			absentSide(), afterSide(entry))
	}
	for _, entry := range changes.Removed {
		if entry.Kind == KindDirectory {
			aside.line("directory removed: %s", entry.Path)
			continue
		}
		out.unifiedFile(entry.Path, unifiedRemoved,
			store.storedSide(entry), absentSide())
	}
	for _, change := range changes.Changed {
		if change.Before.Kind == KindDirectory ||
			change.After.Kind == KindDirectory {
			aside.line("directory changed: %s", change.After.Path)
			continue
		}
		out.unifiedFile(change.After.Path, unifiedChanged,
			store.storedSide(change.Before), afterSide(change.After))
	}
	if out.err != nil {
		return out.err
	}
	return aside.err
}

func (writer *lineWriter) unifiedFile(
	path string, status unifiedStatus, before, after unifiedSide,
) {
	fromName, toName := "a/"+path, "b/"+path
	writer.line("diff --git a/%s b/%s", path, path)
	indexMode := ""
	switch {
	case status == unifiedAdded:
		fromName = "/dev/null"
		writer.line("new file mode %s", after.mode)
	case status == unifiedRemoved:
		toName = "/dev/null"
		writer.line("deleted file mode %s", before.mode)
	case before.mode != after.mode:
		writer.line("old mode %s", before.mode)
		writer.line("new mode %s", after.mode)
	default:
		indexMode = " " + after.mode
	}
	writer.line("index %s..%s%s", abbreviateDigest(before.digest),
		abbreviateDigest(after.digest), indexMode)
	if !before.text || !after.text {
		writer.line("Binary files %s and %s differ", fromName, toName)
		return
	}
	for _, line := range textdiff.Unified(before.lines, after.lines,
		fromName, toName, unifiedContextLines, true) {
		writer.line("%s", line)
	}
}
