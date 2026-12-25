// Package tomledit edits TOML documents while keeping formatting and comments.
package tomledit

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

type tokenKind int

const (
	tokenEOF tokenKind = iota
	tokenNewline
	tokenComment
	tokenLBracket
	tokenRBracket
	tokenLBrace
	tokenRBrace
	tokenEquals
	tokenComma
	tokenDot
	tokenBare
	tokenBasicString
	tokenMultiBasicString
	tokenLiteralString
	tokenMultiLiteralString
)

type token struct {
	kind  tokenKind
	start int
	end   int
}

func (k tokenKind) isString() bool {
	return k == tokenBasicString ||
		k == tokenMultiBasicString ||
		k == tokenLiteralString ||
		k == tokenMultiLiteralString
}

func singleCharTokenKind(ch byte) (tokenKind, bool) {
	switch ch {
	case '[':
		return tokenLBracket, true
	case ']':
		return tokenRBracket, true
	case '{':
		return tokenLBrace, true
	case '}':
		return tokenRBrace, true
	case '=':
		return tokenEquals, true
	case ',':
		return tokenComma, true
	case '.':
		return tokenDot, true
	default:
		return tokenEOF, false
	}
}

func tokenize(src string) ([]token, error) {
	var tokens []token
	index := 0
	for index < len(src) {
		ch := src[index]
		if kind, ok := singleCharTokenKind(ch); ok {
			tokens = append(tokens, token{
				kind:  kind,
				start: index,
				end:   index + 1,
			})
			index++
			continue
		}
		switch ch {
		case ' ', '\t':
			index++
		case '\r':
			start := index
			if index+1 < len(src) && src[index+1] == '\n' {
				index += 2
				tokens = append(tokens, token{
					kind:  tokenNewline,
					start: start,
					end:   index,
				})
				continue
			}
			return nil, fmt.Errorf(
				"unexpected carriage return at offset %d", start)
		case '\n':
			tokens = append(tokens, token{
				kind:  tokenNewline,
				start: index,
				end:   index + 1,
			})
			index++
		case '#':
			start := index
			for index < len(src) && src[index] != '\n' && src[index] != '\r' {
				index++
			}
			tokens = append(tokens, token{
				kind:  tokenComment,
				start: start,
				end:   index,
			})
		case '"':
			tok, next, err := scanBasicString(src, index)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, tok)
			index = next
		case '\'':
			tok, next, err := scanLiteralString(src, index)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, tok)
			index = next
		default:
			start := index
			for index < len(src) && !isDelimiterByte(src[index]) {
				index++
			}
			tokens = append(tokens, token{
				kind:  tokenBare,
				start: start,
				end:   index,
			})
		}
	}
	tokens = append(tokens, token{
		kind:  tokenEOF,
		start: len(src),
		end:   len(src),
	})
	return tokens, nil
}

func isDelimiterByte(ch byte) bool {
	if _, ok := singleCharTokenKind(ch); ok {
		return true
	}
	switch ch {
	case ' ', '\t', '\r', '\n', '#', '"', '\'':
		return true
	default:
		return false
	}
}

func scanBasicString(src string, start int) (token, int, error) {
	if strings.HasPrefix(src[start:], `"""`) {
		return scanMultiBasicString(src, start)
	}
	index := start + 1
	for index < len(src) {
		ch := src[index]
		if ch == '\n' || ch == '\r' {
			return token{}, 0, fmt.Errorf(
				"unterminated string at offset %d", start)
		}
		if ch == '\\' {
			if index+1 >= len(src) {
				return token{}, 0, fmt.Errorf(
					"unterminated escape at offset %d", index)
			}
			if src[index+1] == '\n' || src[index+1] == '\r' {
				return token{}, 0, fmt.Errorf(
					"unterminated string at offset %d", start)
			}
			index += 2
			continue
		}
		if ch == '"' {
			index++
			return token{
				kind:  tokenBasicString,
				start: start,
				end:   index,
			}, index, nil
		}
		index++
	}
	return token{}, 0, fmt.Errorf("unterminated string at offset %d", start)
}

func scanMultiBasicString(src string, start int) (token, int, error) {
	index := start + 3
	for index < len(src) {
		ch := src[index]
		if ch == '\\' {
			if index+1 >= len(src) {
				return token{}, 0, fmt.Errorf(
					"unterminated escape at offset %d", index)
			}
			// A line-ending backslash trims trailing spaces and newlines.
			if after, ok := skipLineEndingBackslash(src, index); ok {
				index = after
				continue
			}
			index += 2
			continue
		}
		if ch == '"' {
			run := 0
			for index+run < len(src) && src[index+run] == '"' {
				run++
			}
			if run < 3 {
				index += run
				continue
			}
			// TOML allows one or two extra quotes immediately before `"""`.
			if run > 5 {
				return token{}, 0, fmt.Errorf(
					"too many quotes at offset %d", index)
			}
			index += run
			return token{
				kind:  tokenMultiBasicString,
				start: start,
				end:   index,
			}, index, nil
		}
		index++
	}
	return token{}, 0, fmt.Errorf(
		"unterminated multiline string at offset %d", start)
}

func scanLiteralString(src string, start int) (token, int, error) {
	if strings.HasPrefix(src[start:], `'''`) {
		return scanMultiLiteralString(src, start)
	}
	index := start + 1
	for index < len(src) {
		ch := src[index]
		if ch == '\n' || ch == '\r' {
			return token{}, 0, fmt.Errorf(
				"unterminated literal string at offset %d", start)
		}
		if ch == '\'' {
			index++
			return token{
				kind:  tokenLiteralString,
				start: start,
				end:   index,
			}, index, nil
		}
		index++
	}
	return token{}, 0, fmt.Errorf(
		"unterminated literal string at offset %d", start)
}

func scanMultiLiteralString(src string, start int) (token, int, error) {
	index := start + 3
	for index < len(src) {
		if src[index] == '\'' {
			run := 0
			for index+run < len(src) && src[index+run] == '\'' {
				run++
			}
			if run < 3 {
				index += run
				continue
			}
			if run > 5 {
				return token{}, 0, fmt.Errorf(
					"too many quotes at offset %d", index)
			}
			index += run
			return token{
				kind:  tokenMultiLiteralString,
				start: start,
				end:   index,
			}, index, nil
		}
		index++
	}
	return token{}, 0, fmt.Errorf(
		"unterminated multiline literal string at offset %d", start)
}

func skipLineEndingBackslash(src string, slashPos int) (int, bool) {
	index := slashPos + 1
	for index < len(src) && (src[index] == ' ' || src[index] == '\t') {
		index++
	}
	if index+1 < len(src) && src[index] == '\r' && src[index+1] == '\n' {
		index += 2
	} else if index < len(src) && src[index] == '\n' {
		index++
	} else {
		return 0, false
	}
	for index < len(src) {
		if src[index] == ' ' || src[index] == '\t' || src[index] == '\n' {
			index++
			continue
		}
		if index+1 < len(src) && src[index] == '\r' && src[index+1] == '\n' {
			index += 2
			continue
		}
		break
	}
	return index, true
}

func quoteTOMLString(text string) string {
	var builder strings.Builder
	builder.Grow(len(text) + 2)
	builder.WriteByte('"')
	for _, r := range text {
		switch r {
		case '\\':
			builder.WriteString(`\\`)
		case '"':
			builder.WriteString(`\"`)
		case '\b':
			builder.WriteString(`\b`)
		case '\t':
			builder.WriteString(`\t`)
		case '\n':
			builder.WriteString(`\n`)
		case '\f':
			builder.WriteString(`\f`)
		case '\r':
			builder.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&builder, `\u%04x`, r)
			} else {
				builder.WriteRune(r)
			}
		}
	}
	builder.WriteByte('"')
	return builder.String()
}

func decodeStringToken(src string, tok token) (string, error) {
	raw := src[tok.start:tok.end]
	switch tok.kind {
	case tokenBasicString:
		return decodeBasicEscapes(raw[1:len(raw)-1], false)
	case tokenMultiBasicString:
		inner := trimLeadingNewline(raw[3 : len(raw)-3])
		return decodeBasicEscapes(inner, true)
	case tokenLiteralString:
		return raw[1 : len(raw)-1], nil
	case tokenMultiLiteralString:
		return trimLeadingNewline(raw[3 : len(raw)-3]), nil
	default:
		return "", fmt.Errorf("token at offset %d is not a string", tok.start)
	}
}

func decodeKeyToken(src string, tok token) (string, error) {
	switch tok.kind {
	case tokenBare:
		raw := src[tok.start:tok.end]
		if !isBareKey(raw) {
			return "", fmt.Errorf("invalid bare key %q", raw)
		}
		return raw, nil
	case tokenBasicString, tokenLiteralString:
		return decodeStringToken(src, tok)
	default:
		return "", fmt.Errorf("expected key at offset %d", tok.start)
	}
}

func isBareKey(text string) bool {
	if text == "" {
		return false
	}
	for i := 0; i < len(text); i++ {
		ch := text[i]
		isLetter := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if !isLetter && !isDigit && ch != '_' && ch != '-' {
			return false
		}
	}
	return true
}

func trimLeadingNewline(text string) string {
	if strings.HasPrefix(text, "\r\n") {
		return text[2:]
	}
	if strings.HasPrefix(text, "\n") {
		return text[1:]
	}
	return text
}

func decodeBasicEscapes(inner string, multiline bool) (string, error) {
	var builder strings.Builder
	builder.Grow(len(inner))
	for index := 0; index < len(inner); {
		if inner[index] != '\\' {
			builder.WriteByte(inner[index])
			index++
			continue
		}
		if multiline {
			if after, ok := skipLineEndingBackslash(inner, index); ok {
				index = after
				continue
			}
		}
		if index+1 >= len(inner) {
			return "", fmt.Errorf("unterminated escape sequence")
		}
		esc := inner[index+1]
		switch esc {
		case 'b':
			builder.WriteByte('\b')
			index += 2
		case 't':
			builder.WriteByte('\t')
			index += 2
		case 'n':
			builder.WriteByte('\n')
			index += 2
		case 'f':
			builder.WriteByte('\f')
			index += 2
		case 'r':
			builder.WriteByte('\r')
			index += 2
		case '"':
			builder.WriteByte('"')
			index += 2
		case '\\':
			builder.WriteByte('\\')
			index += 2
		case 'u', 'U':
			digits := 4
			if esc == 'U' {
				digits = 8
			}
			if index+2+digits > len(inner) {
				return "", fmt.Errorf("short unicode escape sequence")
			}
			hex := inner[index+2 : index+2+digits]
			code, err := strconv.ParseUint(hex, 16, 32)
			if err != nil {
				return "", fmt.Errorf("invalid unicode escape: %w", err)
			}
			r := rune(code)
			if !utf8.ValidRune(r) {
				return "", fmt.Errorf(
					"invalid unicode scalar value U+%04X", code)
			}
			builder.WriteRune(r)
			index += 2 + digits
		default:
			return "", fmt.Errorf("unsupported escape sequence \\%c", esc)
		}
	}
	return builder.String(), nil
}
