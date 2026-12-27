package tomledit

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Span describes one byte-range replacement in a source string.
type Span struct {
	Start       int
	End         int
	Replacement string
}

// ApplySpans applies `spans` to `src` in one pass. It merges overlapping
// deletions and rejects overlapping non-empty replacements.
func ApplySpans(src string, spans []Span) (string, error) {
	if len(spans) == 0 {
		return src, nil
	}
	ordered := slices.Clone(spans)
	slices.SortStableFunc(ordered, func(a, b Span) int {
		if a.Start != b.Start {
			return cmp.Compare(a.Start, b.Start)
		}
		return cmp.Compare(a.End, b.End)
	})

	var merged []Span
	for _, span := range ordered {
		if span.Start < 0 || span.End < span.Start || span.End > len(src) {
			return "", fmt.Errorf(
				"invalid edit span [%d, %d)", span.Start, span.End)
		}
		if span.Start == span.End && span.Replacement == "" {
			continue
		}
		if len(merged) == 0 {
			merged = append(merged, span)
			continue
		}
		prev := &merged[len(merged)-1]
		if span.Start > prev.End {
			merged = append(merged, span)
			continue
		}
		if span.Start == prev.End {
			if span.Start == span.End && prev.Start == prev.End {
				prev.Replacement += span.Replacement
				continue
			}
			merged = append(merged, span)
			continue
		}
		if prev.Replacement == "" && span.Replacement == "" {
			if span.End > prev.End {
				prev.End = span.End
			}
			continue
		}
		return "", fmt.Errorf("overlapping edit spans [%d, %d) and [%d, %d)",
			prev.Start, prev.End, span.Start, span.End)
	}

	var builder strings.Builder
	builder.Grow(len(src))
	cursor := 0
	for _, span := range merged {
		builder.WriteString(src[cursor:span.Start])
		builder.WriteString(span.Replacement)
		cursor = span.End
	}
	builder.WriteString(src[cursor:])
	return builder.String(), nil
}

func FormatStringArray(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	if len(values) == 1 && len(values[0]) <= 50 {
		return "[" + quoteTOMLString(values[0]) + "]"
	}
	var builder strings.Builder
	builder.WriteString("[\n")
	for _, value := range values {
		builder.WriteString("  ")
		builder.WriteString(quoteTOMLString(value))
		builder.WriteString(",\n")
	}
	builder.WriteString("]")
	return builder.String()
}

func FormatStringArrayInline(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = quoteTOMLString(value)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func FormatIntArray(values []int) string {
	if len(values) == 0 {
		return "[]"
	}
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.Itoa(value)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func FormatKeyPath(path []string) string {
	parts := make([]string, len(path))
	for i, segment := range path {
		if isBareKey(segment) {
			parts[i] = segment
		} else {
			parts[i] = quoteTOMLString(segment)
		}
	}
	return strings.Join(parts, ".")
}

func Set(src string, path []string, formatted string) (string, error) {
	if len(path) == 0 {
		return "", fmt.Errorf("empty TOML key path")
	}
	doc, err := parseDocument(src)
	if err != nil {
		return "", err
	}
	return setInDocument(doc, path, formatted)
}

// SetStringArray formats the value inline when `path` is inside an inline
// table.
func SetStringArray(
	src string, path []string, values []string,
) (string, error) {
	if len(path) == 0 {
		return "", fmt.Errorf("empty TOML key path")
	}
	doc, err := parseDocument(src)
	if err != nil {
		return "", err
	}
	formatted := FormatStringArray(values)
	if targetInsideInlineTable(doc, path) {
		formatted = FormatStringArrayInline(values)
	}
	return setInDocument(doc, path, formatted)
}

func targetInsideInlineTable(doc *document, path []string) bool {
	if ent := doc.findEntry(path); ent != nil {
		return ent.inInlineTable
	}
	ancestor := doc.findAncestorEntry(path)
	return ancestor != nil && ancestor.value.kind == valueInlineTable
}

func setInDocument(
	doc *document, path []string, formatted string,
) (string, error) {
	if err := doc.checkArrayTableConflict(path); err != nil {
		return "", err
	}
	src := doc.src
	if ent := doc.findEntry(path); ent != nil {
		if ent.inInlineTable && strings.Contains(formatted, "\n") {
			return "", fmt.Errorf(
				"inline table key %s cannot take a multiline value",
				FormatKeyPath(path))
		}
		return ApplySpans(src, []Span{{
			Start:       ent.value.start,
			End:         ent.value.end,
			Replacement: formatted,
		}})
	}

	if len(path) == 1 {
		return insertIntoSection(doc, doc.sections[0], path, formatted)
	}

	tablePath := path[:len(path)-1]
	leafKey := path[len(path)-1:]

	if sec := doc.findSection(tablePath); sec != nil {
		return insertIntoSection(doc, sec, leafKey, formatted)
	}

	if ancestor := doc.findAncestorEntry(path); ancestor != nil {
		if ancestor.value.kind != valueInlineTable {
			return "", fmt.Errorf(
				"key %s is not a table", FormatKeyPath(ancestor.fullPath))
		}
		relPath := path[len(ancestor.fullPath):]
		return insertIntoInlineTable(src, ancestor, relPath, formatted)
	}

	ownerSec, lastEnt := doc.findDottedTableOwner(tablePath)
	if ownerSec != nil {
		relPath := path[len(ownerSec.path):]
		return insertAfterEntry(src, lastEnt, relPath, formatted)
	}

	return appendSection(src, tablePath, leafKey, formatted), nil
}

// AppendStringArray appends `additions` to the array at `path` and creates the
// key and table when missing.
func AppendStringArray(
	src string, path []string, additions []string,
) (string, error) {
	if len(path) == 0 {
		return "", fmt.Errorf("empty TOML key path")
	}
	if len(additions) == 0 {
		return src, nil
	}
	doc, err := parseDocument(src)
	if err != nil {
		return "", err
	}
	if err := doc.checkArrayTableConflict(path); err != nil {
		return "", err
	}
	ent := doc.findEntry(path)
	if ent == nil {
		formatted := FormatStringArray(additions)
		if targetInsideInlineTable(doc, path) {
			formatted = FormatStringArrayInline(additions)
		}
		return setInDocument(doc, path, formatted)
	}
	if ent.value.kind != valueArray {
		return "", fmt.Errorf("key %s is not an array", FormatKeyPath(path))
	}

	openBracket := ent.value.start
	closeBracket := ent.value.end - 1
	inside := src[openBracket+1 : closeBracket]
	elements := ent.value.elements

	if strings.Contains(inside, "\n") && !ent.inInlineTable {
		return appendMultilineStringArray(
			src, openBracket, closeBracket, elements, additions)
	}
	return appendInlineStringArray(
		src, doc.tokens, openBracket, closeBracket, elements, additions)
}

func appendMultilineStringArray(
	src string,
	openBracket, closeBracket int,
	elements []arrayElement,
	additions []string,
) (string, error) {
	indent := detectArrayIndent(src[openBracket+1 : closeBracket])
	var insertion strings.Builder
	for _, value := range additions {
		insertion.WriteString(indent)
		insertion.WriteString(quoteTOMLString(value))
		insertion.WriteString(",\n")
	}

	var spans []Span
	closeLineStart := lineStartOf(src, closeBracket)
	if len(elements) > 0 {
		last := elements[len(elements)-1]
		if last.trailingComma < 0 {
			spans = append(spans, Span{
				Start:       last.end,
				End:         last.end,
				Replacement: ",",
			})
		}
		// The closing `]` shares a line with the last element.
		if closeLineStart <= last.end {
			spans = append(spans, Span{
				Start:       closeBracket,
				End:         closeBracket,
				Replacement: "\n" + insertion.String(),
			})
			return ApplySpans(src, spans)
		}
	}

	spans = append(spans, Span{
		Start:       closeLineStart,
		End:         closeLineStart,
		Replacement: insertion.String(),
	})
	return ApplySpans(src, spans)
}

func appendInlineStringArray(
	src string,
	tokens []token,
	openBracket, closeBracket int,
	elements []arrayElement,
	additions []string,
) (string, error) {
	quoted := make([]string, len(additions))
	for i, value := range additions {
		quoted[i] = quoteTOMLString(value)
	}
	joined := strings.Join(quoted, ", ")
	if len(elements) == 0 {
		return ApplySpans(src, []Span{{
			Start:       openBracket + 1,
			End:         closeBracket,
			Replacement: joined,
		}})
	}
	last := elements[len(elements)-1]
	if last.trailingComma >= 0 {
		commaEnd := tokens[last.trailingComma].end
		return ApplySpans(src, []Span{{
			Start:       commaEnd,
			End:         commaEnd,
			Replacement: " " + joined,
		}})
	}
	return ApplySpans(src, []Span{{
		Start:       last.end,
		End:         last.end,
		Replacement: ", " + joined,
	}})
}

// RemoveStringArray deletes matching string elements from the array at `path`.
// When `normalize` is non-nil, comparisons use normalized values.
func RemoveStringArray(
	src string,
	path []string,
	targets []string,
	normalize func(string) string,
) (string, bool, error) {
	if len(path) == 0 {
		return "", false, fmt.Errorf("empty TOML key path")
	}
	if len(targets) == 0 {
		return src, false, nil
	}
	doc, err := parseDocument(src)
	if err != nil {
		return "", false, err
	}
	if err := doc.checkArrayTableConflict(path); err != nil {
		return "", false, err
	}
	ent := doc.findEntry(path)
	if ent == nil {
		return src, false, nil
	}
	if ent.value.kind != valueArray {
		return "", false, fmt.Errorf(
			"key %s is not an array", FormatKeyPath(path))
	}
	elements := ent.value.elements
	if len(elements) == 0 {
		return src, false, nil
	}
	for _, el := range elements {
		if !el.isString {
			return "", false, fmt.Errorf(
				"array %s contains a non-string element", FormatKeyPath(path))
		}
	}

	removeSet := make(map[string]bool, len(targets))
	for _, target := range targets {
		if normalize != nil {
			removeSet[normalize(target)] = true
		} else {
			removeSet[target] = true
		}
	}

	removeMask := make([]bool, len(elements))
	removedCount := 0
	for i, el := range elements {
		keyVal := el.strVal
		if normalize != nil {
			keyVal = normalize(keyVal)
		}
		if removeSet[keyVal] {
			removeMask[i] = true
			removedCount++
		}
	}
	if removedCount == 0 {
		return src, false, nil
	}

	inside := src[ent.value.start+1 : ent.value.end-1]
	if !strings.Contains(inside, "\n") {
		return removeInlineArrayElements(src, ent.value, removeMask)
	}
	return removeMultilineArrayElements(
		doc, ent.value, removeMask, removedCount)
}

func removeInlineArrayElements(
	src string, arr valueNode, removeMask []bool,
) (string, bool, error) {
	var kept []string
	for i, el := range arr.elements {
		if !removeMask[i] {
			kept = append(kept, src[el.start:el.end])
		}
	}
	updated, err := ApplySpans(src, []Span{{
		Start:       arr.start + 1,
		End:         arr.end - 1,
		Replacement: strings.Join(kept, ", "),
	}})
	return updated, err == nil, err
}

func removeMultilineArrayElements(
	doc *document, arr valueNode, removeMask []bool, removedCount int,
) (string, bool, error) {
	src := doc.src
	openBracket := arr.start
	closeBracket := arr.end - 1

	if removedCount == len(arr.elements) &&
		!hasStandaloneCommentInArray(doc, arr) {
		updated, err := ApplySpans(src, []Span{{
			Start:       openBracket + 1,
			End:         closeBracket,
			Replacement: "",
		}})
		return updated, err == nil, err
	}

	openLineEnd := lineEndOf(src, openBracket)
	closeLineStart := lineStartOf(src, closeBracket)

	var spans []Span
	for i, el := range arr.elements {
		if !removeMask[i] {
			continue
		}
		lineStart := max(lineStartOf(src, el.start), openBracket+1)
		lineEnd := min(lineEndOf(src, el.end), closeBracket)

		sharesBracketLine := el.start < openLineEnd || el.end >= closeLineStart
		hasCommaAfterLine := el.trailingComma >= 0 &&
			doc.tokens[el.trailingComma].end > lineEnd
		if !sharesBracketLine && !hasCommaAfterLine &&
			!hasKeptContentOnLines(
				doc.tokens, arr.elements, removeMask, lineStart, lineEnd) {
			spans = append(spans, Span{Start: lineStart, End: lineEnd})
			continue
		}

		cutStart, cutEnd := inlineElementRemovalSpan(
			src, doc.tokens, el, lineStart, closeBracket)
		spans = append(spans, Span{Start: cutStart, End: cutEnd})
	}

	updated, err := ApplySpans(src, spans)
	return updated, err == nil, err
}

func hasStandaloneCommentInArray(doc *document, arr valueNode) bool {
	for i := arr.openToken + 1; i < arr.closeToken; i++ {
		tok := doc.tokens[i]
		if tok.kind != tokenComment {
			continue
		}
		cLineStart := lineStartOf(doc.src, tok.start)
		cLineEnd := lineEndOf(doc.src, tok.end)
		overlapsElement := false
		for _, el := range arr.elements {
			if el.end > cLineStart && el.start < cLineEnd {
				overlapsElement = true
				break
			}
		}
		if !overlapsElement {
			return true
		}
	}
	return false
}

func hasKeptContentOnLines(
	tokens []token,
	elements []arrayElement,
	removeMask []bool,
	lineStart, lineEnd int,
) bool {
	for i, other := range elements {
		if removeMask[i] {
			continue
		}
		if other.end > lineStart && other.start < lineEnd {
			return true
		}
		if other.trailingComma >= 0 {
			comma := tokens[other.trailingComma]
			if comma.end > lineStart && comma.start < lineEnd {
				return true
			}
		}
	}
	return false
}

func inlineElementRemovalSpan(
	src string, tokens []token, el arrayElement, lineStart, limit int,
) (int, int) {
	cutStart := el.start
	cutEnd := el.end
	if el.trailingComma >= 0 {
		comma := tokens[el.trailingComma]
		if comma.end <= limit {
			rest := comma.end
			for rest < limit && (src[rest] == ' ' || src[rest] == '\t') {
				rest++
			}
			return cutStart, rest
		}
	}
	if el.leadingComma >= 0 {
		comma := tokens[el.leadingComma]
		if comma.start >= lineStart {
			return comma.start, cutEnd
		}
	}
	return cutStart, cutEnd
}

func insertIntoSection(
	doc *document, sec *section, relPath []string, formatted string,
) (string, error) {
	return insertKeyLine(doc.src, sectionInsertOffset(doc.src, sec),
		relPath, formatted)
}

func sectionInsertOffset(src string, sec *section) int {
	if len(sec.entries) > 0 {
		last := sec.entries[len(sec.entries)-1]
		return lineEndOf(src, last.value.end)
	}
	insertAt := trimTrailingBlankLines(src, sec.bodyStart, sec.end)
	if sec.end < len(src) {
		// Comment blocks separated by a blank line belong to the next header.
		beforeComments := insertAt
		for beforeComments > sec.bodyStart {
			prevStart := lineStartOf(src, beforeComments-1)
			trimmed := strings.TrimSpace(src[prevStart:beforeComments])
			if !strings.HasPrefix(trimmed, "#") {
				break
			}
			beforeComments = prevStart
		}
		if beforeComments < insertAt && beforeComments > sec.bodyStart {
			prevStart := lineStartOf(src, beforeComments-1)
			if strings.TrimSpace(src[prevStart:beforeComments]) == "" {
				return trimTrailingBlankLines(
					src, sec.bodyStart, beforeComments)
			}
		}
	}
	return insertAt
}

func trimTrailingBlankLines(src string, start, end int) int {
	for end > start {
		prevStart := lineStartOf(src, end-1)
		if strings.TrimSpace(src[prevStart:end]) != "" {
			break
		}
		end = prevStart
	}
	return end
}

func insertAfterEntry(
	src string, ent *entry, relPath []string, formatted string,
) (string, error) {
	return insertKeyLine(src, lineEndOf(src, ent.value.end), relPath, formatted)
}

func insertKeyLine(
	src string, insertAt int, relPath []string, formatted string,
) (string, error) {
	var replacement strings.Builder
	if insertAt > 0 && src[insertAt-1] != '\n' {
		replacement.WriteByte('\n')
	}
	replacement.WriteString(FormatKeyPath(relPath))
	replacement.WriteString(" = ")
	replacement.WriteString(formatted)
	replacement.WriteByte('\n')
	return ApplySpans(src, []Span{{
		Start:       insertAt,
		End:         insertAt,
		Replacement: replacement.String(),
	}})
}

func insertIntoInlineTable(
	src string, parent *entry, relPath []string, formatted string,
) (string, error) {
	if strings.Contains(formatted, "\n") {
		return "", fmt.Errorf("inline table %s cannot take a multiline value",
			FormatKeyPath(parent.fullPath))
	}
	assignment := FormatKeyPath(relPath) + " = " + formatted
	if len(parent.value.entries) == 0 {
		return ApplySpans(src, []Span{{
			Start:       parent.value.start + 1,
			End:         parent.value.end - 1,
			Replacement: " " + assignment + " ",
		}})
	}
	last := parent.value.entries[len(parent.value.entries)-1]
	return ApplySpans(src, []Span{{
		Start:       last.value.end,
		End:         last.value.end,
		Replacement: ", " + assignment,
	}})
}

func appendSection(
	src string, tablePath, leafKey []string, formatted string,
) string {
	var builder strings.Builder
	builder.WriteString(src)
	if src != "" && !strings.HasSuffix(src, "\n") {
		builder.WriteByte('\n')
	}
	hasBlankEnd := strings.HasSuffix(src, "\n\n") ||
		strings.HasSuffix(src, "\r\n\r\n")
	if strings.TrimSpace(src) != "" && !hasBlankEnd {
		builder.WriteByte('\n')
	}
	builder.WriteByte('[')
	builder.WriteString(FormatKeyPath(tablePath))
	builder.WriteString("]\n")
	builder.WriteString(FormatKeyPath(leafKey))
	builder.WriteString(" = ")
	builder.WriteString(formatted)
	builder.WriteByte('\n')
	return builder.String()
}

func detectArrayIndent(inside string) string {
	offset := 0
	for offset < len(inside) {
		end := lineEndOf(inside, offset)
		line := inside[offset:end]
		offset = end
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		spaces := len(line) - len(strings.TrimLeft(line, " \t"))
		if spaces > 0 {
			return line[:spaces]
		}
	}
	return "  "
}

func lineStartOf(src string, offset int) int {
	if offset <= 0 {
		return 0
	}
	if offset > len(src) {
		offset = len(src)
	}
	return strings.LastIndexByte(src[:offset], '\n') + 1
}

func lineEndOf(src string, offset int) int {
	if offset >= len(src) {
		return len(src)
	}
	if rel := strings.IndexByte(src[offset:], '\n'); rel >= 0 {
		return offset + rel + 1
	}
	return len(src)
}
