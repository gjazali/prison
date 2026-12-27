package tomledit

import (
	"fmt"
	"slices"
)

type document struct {
	src           string
	tokens        []token
	sections      []*section
	arrayPrefixes [][]string
}

type section struct {
	path        []string
	isArray     bool
	headerStart int
	bodyStart   int
	end         int
	entries     []*entry
}

type entry struct {
	fullPath      []string
	inInlineTable bool
	value         valueNode
}

type valueKind int

const (
	valueScalar valueKind = iota
	valueArray
	valueInlineTable
)

type valueNode struct {
	kind       valueKind
	start      int
	end        int
	openToken  int
	closeToken int
	elements   []arrayElement
	entries    []*entry
}

type arrayElement struct {
	start         int
	end           int
	isString      bool
	strVal        string
	leadingComma  int
	trailingComma int
}

type parser struct {
	src    string
	tokens []token
	pos    int
}

func parseDocument(src string) (*document, error) {
	tokens, err := tokenize(src)
	if err != nil {
		return nil, err
	}
	p := &parser{src: src, tokens: tokens}
	doc := &document{src: src, tokens: tokens}

	root := &section{
		headerStart: 0,
		bodyStart:   0,
		end:         len(src),
	}
	doc.sections = append(doc.sections, root)
	current := root

	for p.peek().kind != tokenEOF {
		if p.peek().kind == tokenNewline || p.peek().kind == tokenComment {
			p.pos++
			continue
		}
		if p.peek().kind == tokenLBracket {
			sec, err := p.parseSectionHeader()
			if err != nil {
				return nil, err
			}
			current.end = sec.headerStart
			doc.sections = append(doc.sections, sec)
			if sec.isArray {
				doc.arrayPrefixes = append(doc.arrayPrefixes, sec.path)
			}
			current = sec
			continue
		}
		ent, err := p.parseEntry(current.path, false)
		if err != nil {
			return nil, err
		}
		current.entries = append(current.entries, ent)
		if err := p.expectLineEnd(); err != nil {
			return nil, err
		}
	}
	current.end = len(src)
	return doc, nil
}

func (p *parser) peek() token {
	return p.tokens[p.pos]
}

func (p *parser) parseSectionHeader() (*section, error) {
	open := p.peek()
	p.pos++

	isArray := false
	if p.peek().kind == tokenLBracket && p.peek().start == open.end {
		isArray = true
		p.pos++
	}

	path, err := p.parseKeyPath()
	if err != nil {
		return nil, err
	}

	if p.peek().kind != tokenRBracket {
		return nil, fmt.Errorf(
			"expected ']' in table header at offset %d", p.peek().start)
	}
	firstClose := p.peek()
	p.pos++

	if isArray {
		if p.peek().kind != tokenRBracket || p.peek().start != firstClose.end {
			return nil, fmt.Errorf(
				"expected ']]' in array table header at offset %d",
				p.peek().start)
		}
		p.pos++
	}

	if err := p.expectLineEnd(); err != nil {
		return nil, err
	}
	bodyStart := p.peek().start
	if p.pos > 0 && p.tokens[p.pos-1].kind == tokenNewline {
		bodyStart = p.tokens[p.pos-1].end
	}
	return &section{
		path:        path,
		isArray:     isArray,
		headerStart: lineStartOf(p.src, open.start),
		bodyStart:   bodyStart,
		end:         len(p.src),
	}, nil
}

func (p *parser) parseEntry(
	prefix []string, inInlineTable bool,
) (*entry, error) {
	keyPath, err := p.parseKeyPath()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tokenEquals {
		return nil, fmt.Errorf(
			"expected '=' after key at offset %d", p.peek().start)
	}
	p.pos++

	fullPath := make([]string, 0, len(prefix)+len(keyPath))
	fullPath = append(fullPath, prefix...)
	fullPath = append(fullPath, keyPath...)

	val, err := p.parseValue(fullPath)
	if err != nil {
		return nil, err
	}
	return &entry{
		fullPath:      fullPath,
		inInlineTable: inInlineTable,
		value:         val,
	}, nil
}

func (p *parser) parseKeyPath() ([]string, error) {
	segment, err := decodeKeyToken(p.src, p.peek())
	if err != nil {
		return nil, err
	}
	p.pos++
	segments := []string{segment}
	for p.peek().kind == tokenDot {
		p.pos++
		segment, err = decodeKeyToken(p.src, p.peek())
		if err != nil {
			return nil, err
		}
		p.pos++
		segments = append(segments, segment)
	}
	return segments, nil
}

func (p *parser) parseValue(fullPath []string) (valueNode, error) {
	tok := p.peek()
	switch tok.kind {
	case tokenLBracket:
		return p.parseArray()
	case tokenLBrace:
		return p.parseInlineTable(fullPath)
	case tokenBasicString, tokenMultiBasicString,
		tokenLiteralString, tokenMultiLiteralString:
		p.pos++
		return valueNode{
			kind:       valueScalar,
			start:      tok.start,
			end:        tok.end,
			openToken:  p.pos - 1,
			closeToken: p.pos - 1,
		}, nil
	case tokenBare:
		firstIdx := p.pos
		start := tok.start
		end := tok.end
		for {
			cur := p.peek()
			if cur.kind != tokenBare && cur.kind != tokenDot {
				break
			}
			end = cur.end
			p.pos++
		}
		return valueNode{
			kind:       valueScalar,
			start:      start,
			end:        end,
			openToken:  firstIdx,
			closeToken: p.pos - 1,
		}, nil
	default:
		return valueNode{}, fmt.Errorf("missing value at offset %d", tok.start)
	}
}

func (p *parser) parseArray() (valueNode, error) {
	openIdx := p.pos
	openTok := p.peek()
	p.pos++

	var elements []arrayElement
	lastCommaIdx := -1
	needComma := false

	for {
		p.skipTrivia()
		if p.peek().kind == tokenRBracket {
			closeIdx := p.pos
			closeTok := p.peek()
			p.pos++
			return valueNode{
				kind:       valueArray,
				start:      openTok.start,
				end:        closeTok.end,
				openToken:  openIdx,
				closeToken: closeIdx,
				elements:   elements,
			}, nil
		}
		if p.peek().kind == tokenEOF {
			return valueNode{}, fmt.Errorf(
				"unterminated array at offset %d", openTok.start)
		}
		if needComma {
			if p.peek().kind != tokenComma {
				return valueNode{}, fmt.Errorf(
					"expected ',' or ']' in array at offset %d", p.peek().start)
			}
			commaIdx := p.pos
			if len(elements) > 0 {
				elements[len(elements)-1].trailingComma = commaIdx
			}
			lastCommaIdx = commaIdx
			p.pos++
			needComma = false
			continue
		}

		firstTokIdx := p.pos
		elemTok := p.peek()
		val, err := p.parseValue(nil)
		if err != nil {
			return valueNode{}, err
		}
		el := arrayElement{
			start:         val.start,
			end:           val.end,
			leadingComma:  lastCommaIdx,
			trailingComma: -1,
		}
		singleTok := firstTokIdx == p.pos-1
		if val.kind == valueScalar && elemTok.kind.isString() && singleTok {
			decoded, err := decodeStringToken(p.src, elemTok)
			if err != nil {
				return valueNode{}, err
			}
			el.isString = true
			el.strVal = decoded
		}
		elements = append(elements, el)
		lastCommaIdx = -1
		needComma = true
	}
}

func (p *parser) parseInlineTable(prefix []string) (valueNode, error) {
	openIdx := p.pos
	openTok := p.peek()
	p.pos++

	var entries []*entry
	needComma := false
	for {
		if p.peek().kind == tokenRBrace {
			closeIdx := p.pos
			closeTok := p.peek()
			p.pos++
			return valueNode{
				kind:       valueInlineTable,
				start:      openTok.start,
				end:        closeTok.end,
				openToken:  openIdx,
				closeToken: closeIdx,
				entries:    entries,
			}, nil
		}
		if p.peek().kind == tokenEOF || p.peek().kind == tokenNewline {
			return valueNode{}, fmt.Errorf(
				"unterminated inline table at offset %d", openTok.start)
		}
		if needComma {
			if p.peek().kind != tokenComma {
				return valueNode{}, fmt.Errorf(
					"expected ',' or '}' in inline table at offset %d",
					p.peek().start)
			}
			p.pos++
			needComma = false
			continue
		}
		ent, err := p.parseEntry(prefix, true)
		if err != nil {
			return valueNode{}, err
		}
		entries = append(entries, ent)
		needComma = true
	}
}

func (p *parser) skipTrivia() {
	for p.peek().kind == tokenNewline || p.peek().kind == tokenComment {
		p.pos++
	}
}

func (p *parser) expectLineEnd() error {
	if p.peek().kind == tokenComment {
		p.pos++
	}
	if p.peek().kind == tokenNewline {
		p.pos++
		return nil
	}
	if p.peek().kind == tokenEOF {
		return nil
	}
	return fmt.Errorf("unexpected token at offset %d", p.peek().start)
}

func (doc *document) hasArrayPrefix(path []string) bool {
	for _, prefix := range doc.arrayPrefixes {
		if len(prefix) <= len(path) &&
			slices.Equal(prefix, path[:len(prefix)]) {
			return true
		}
	}
	return false
}

func (doc *document) checkArrayTableConflict(path []string) error {
	for _, prefix := range doc.arrayPrefixes {
		if len(prefix) <= len(path) &&
			slices.Equal(prefix, path[:len(prefix)]) {
			return fmt.Errorf(
				"key %s is an array of tables", FormatKeyPath(prefix))
		}
		if len(path) < len(prefix) &&
			slices.Equal(path, prefix[:len(path)]) {
			return fmt.Errorf(
				"key %s is a table", FormatKeyPath(path))
		}
	}
	return nil
}

func (doc *document) findEntry(path []string) *entry {
	for _, sec := range doc.sections {
		if sec.isArray || doc.hasArrayPrefix(sec.path) {
			continue
		}
		if found := findEntryInList(sec.entries, path); found != nil {
			return found
		}
	}
	return nil
}

func (doc *document) findAncestorEntry(path []string) *entry {
	for depth := len(path) - 1; depth >= 1; depth-- {
		if ent := doc.findEntry(path[:depth]); ent != nil {
			return ent
		}
	}
	return nil
}

func findEntryInList(entries []*entry, path []string) *entry {
	for _, ent := range entries {
		if slices.Equal(ent.fullPath, path) {
			return ent
		}
		if ent.value.kind == valueInlineTable {
			if found := findEntryInList(ent.value.entries, path); found != nil {
				return found
			}
		}
	}
	return nil
}

func (doc *document) findSection(path []string) *section {
	for _, sec := range doc.sections {
		if sec.isArray || doc.hasArrayPrefix(sec.path) {
			continue
		}
		if slices.Equal(sec.path, path) {
			return sec
		}
	}
	return nil
}

// findDottedTableOwner finds the non-array section and last entry that define
// `tablePath` with dotted keys.
func (doc *document) findDottedTableOwner(
	tablePath []string,
) (*section, *entry) {
	if len(tablePath) == 0 {
		return nil, nil
	}
	var ownerSec *section
	var lastEnt *entry
	for _, sec := range doc.sections {
		if sec.isArray || doc.hasArrayPrefix(sec.path) ||
			len(sec.path) >= len(tablePath) {
			continue
		}
		if !slices.Equal(sec.path, tablePath[:len(sec.path)]) {
			continue
		}
		for _, ent := range sec.entries {
			if len(ent.fullPath) > len(tablePath) &&
				slices.Equal(ent.fullPath[:len(tablePath)], tablePath) {
				ownerSec = sec
				lastEnt = ent
			}
		}
	}
	return ownerSec, lastEnt
}
