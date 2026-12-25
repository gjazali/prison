package checkpoint

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"prison/internal/textdiff"
)

const reportLabelWidth = 15

const (
	maximumDiffLinesPerFile = 60
	maximumDiffLinesTotal   = 400
	reportContextLines      = 2
)

type ReportOptions struct {
	Full       bool
	TargetID   string
	GitChanges []GitChange
}

type ReportResult struct {
	Withheld int
}

func reportRow(label, path, note string) string {
	return fmt.Sprintf("  %-*s%s%s", reportLabelWidth, label, path, note)
}

func WriteReport(
	destination io.Writer, store *Store, identifier string,
	changes Changes, options ReportOptions,
) (ReportResult, error) {
	var project *os.Root
	if options.TargetID == "" {
		opened, err := store.openProject()
		if err != nil {
			return ReportResult{}, err
		}
		defer opened.Close()
		project = opened
	}

	out := &lineWriter{destination: destination}
	if options.TargetID != "" {
		out.line("%d path(s) changed between checkpoint %s and checkpoint %s.",
			changes.Count(), identifier, options.TargetID)
	} else {
		out.line("%d path(s) changed since checkpoint %s.",
			changes.Count(), identifier)
	}
	if len(options.GitChanges) > 0 {
		out.line("")
		for _, change := range options.GitChanges {
			out.line("  %-*s%s",
				reportLabelWidth, "git", FormatGitChange(change))
		}
	}
	out.line("")

	for _, entry := range changes.Added {
		var isText func() bool
		if options.TargetID != "" {
			isText = func() bool {
				return store.sniffStoredIsText(entry.Digest)
			}
		} else {
			isText = func() bool {
				return sniffProjectIsText(project, entry.Path)
			}
		}
		out.line("%s", reportRow("added", entry.Path,
			describeEntry(entry, isText, true)))
	}
	for _, entry := range changes.Removed {
		note := describeEntry(entry, func() bool {
			return store.sniffStoredIsText(entry.Digest)
		}, false)
		out.line("%s", reportRow("removed", entry.Path, note))
	}

	printed, withheld := 0, 0
	for _, change := range changes.Changed {
		before, after := change.Before, change.After
		if before.Kind != after.Kind {
			out.line("%s", reportRow("changed", after.Path,
				fmt.Sprintf(" (%s became %s)", before.Kind, after.Kind)))
			continue
		}
		out.line("%s", reportRow("changed", after.Path,
			describeModeChange(before.Mode, after.Mode)))
		switch after.Kind {
		case KindDirectory:
			continue
		case KindLink:
			writeLinkChange(out, store, project, before, after,
				options.TargetID)
			continue
		}

		previousLines, previousIsText := store.storedText(before.Digest)
		var currentLines []string
		var currentIsText bool
		if options.TargetID != "" {
			currentLines, currentIsText = store.storedText(after.Digest)
		} else {
			currentLines, currentIsText = projectText(project, after.Path)
		}
		if !previousIsText || !currentIsText {
			out.line("    (binary file, contents differ)")
			continue
		}
		if !options.Full && printed >= maximumDiffLinesTotal {
			withheld++
			continue
		}
		lines := textdiff.Unified(previousLines, currentLines,
			"a/"+after.Path, "b/"+after.Path, reportContextLines, false)
		if len(lines) > 2 {
			lines = lines[2:]
		} else {
			lines = nil
		}
		if !options.Full && len(lines) > maximumDiffLinesPerFile {
			remaining := len(lines) - maximumDiffLinesPerFile
			lines = append(
				lines[:maximumDiffLinesPerFile:maximumDiffLinesPerFile],
				fmt.Sprintf("... %d more lines", remaining))
		}
		for _, line := range lines {
			out.line("    %s", line)
		}
		printed += len(lines)
	}

	if withheld > 0 {
		out.line("")
		out.line("%d more changed path(s) not shown.", withheld)
	}
	return ReportResult{Withheld: withheld}, out.err
}

func writeLinkChange(
	out *lineWriter, store *Store, project *os.Root,
	before, after Entry, targetID string,
) {
	previousTarget, previousErr := store.Blob(before.Digest)
	var currentTarget string
	var currentErr error
	if targetID != "" {
		var targetBytes []byte
		targetBytes, currentErr = store.Blob(after.Digest)
		currentTarget = string(targetBytes)
	} else {
		currentTarget, currentErr = project.Readlink(
			filepath.FromSlash(after.Path))
	}
	if previousErr != nil || currentErr != nil {
		out.line("    (symlink, target unreadable)")
		return
	}
	out.line("    (symlink: %s -> %s)", previousTarget, currentTarget)
}

func describeEntry(
	entry Entry, isText func() bool, showExecutable bool,
) string {
	switch entry.Kind {
	case KindDirectory:
		return "/"
	case KindLink:
		return " (symlink)"
	}
	if !isText() {
		return " (binary)"
	}
	if showExecutable && entry.Mode&0o111 != 0 {
		return " (executable)"
	}
	return ""
}

func describeModeChange(previous, current os.FileMode) string {
	previousExecutable := previous&0o111 != 0
	currentExecutable := current&0o111 != 0
	switch {
	case currentExecutable && !previousExecutable:
		return " (became executable)"
	case previousExecutable && !currentExecutable:
		return " (no longer executable)"
	}
	return ""
}

func sniffProjectIsText(project *os.Root, relativePath string) bool {
	if project == nil {
		return false
	}
	handle, err := openRegularFile(project, filepath.FromSlash(relativePath))
	if err != nil {
		return false
	}
	defer handle.Close()
	return sniffReaderIsText(handle)
}

func (store *Store) sniffStoredIsText(digest string) bool {
	reader, err := store.OpenBlobReader(digest)
	if err != nil {
		return false
	}
	defer reader.Close()
	return sniffReaderIsText(reader)
}

func sniffReaderIsText(reader io.Reader) bool {
	probe := make([]byte, sniffBytes)
	count, err := io.ReadFull(reader, probe)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) &&
		!errors.Is(err, io.EOF) {
		return false
	}
	return IsText(probe[:count])
}
