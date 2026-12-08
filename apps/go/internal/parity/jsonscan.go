package parity

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// scalar is one string or number of a JSON text: where it stands in the text
// and what it says.
type scalar struct {
	// start and end bound the scalar in the text, quotes included for a string.
	start, end int
	quoted     bool
	// value is the decoded string, or the number exactly as written.
	value string
}

var errNotJSON = errors.New("the body is not JSON")

// scalarsByPointer maps the JSON pointer (RFC 6901) of every string and
// number in a JSON text to its place in the text. Literals (true, false,
// null) are not listed: nothing volatile is ever one.
//
// The spans are what lets a captured value be replaced in the body the Go
// Control actually sent, without re-encoding the body: re-encoding would hide
// exactly the differences in key order and escaping the comparison exists to
// find.
func scalarsByPointer(text []byte) (map[string]scalar, error) {
	if !json.Valid(text) {
		return nil, errNotJSON
	}

	scanner := jsonScanner{text: text, scalars: map[string]scalar{}}
	scanner.value("")

	return scanner.scalars, nil
}

// jsonScanner walks a text json.Valid has accepted, so it does not check
// syntax again; it only needs to know where each value starts and ends.
type jsonScanner struct {
	text    []byte
	offset  int
	scalars map[string]scalar
}

func (scanner *jsonScanner) skipSpace() {
	for scanner.offset < len(scanner.text) {
		switch scanner.text[scanner.offset] {
		case ' ', '\t', '\n', '\r':
			scanner.offset++
		default:
			return
		}
	}
}

// string consumes a string and returns its span and decoded value.
func (scanner *jsonScanner) string() (int, int, string) {
	start := scanner.offset
	scanner.offset++
	for scanner.text[scanner.offset] != '"' {
		if scanner.text[scanner.offset] == '\\' {
			scanner.offset++
		}
		scanner.offset++
	}
	scanner.offset++

	var decoded string
	// The text is valid JSON, so the span is a valid JSON string.
	_ = json.Unmarshal(scanner.text[start:scanner.offset], &decoded)

	return start, scanner.offset, decoded
}

func pointerSegment(key string) string {
	return strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}

func (scanner *jsonScanner) value(pointer string) {
	scanner.skipSpace()
	switch first := scanner.text[scanner.offset]; {
	case first == '{':
		scanner.offset++
		scanner.skipSpace()
		for scanner.text[scanner.offset] != '}' {
			_, _, key := scanner.string()
			scanner.skipSpace()
			scanner.offset++ // the colon
			scanner.value(pointer + "/" + pointerSegment(key))
			scanner.skipSpace()
			if scanner.text[scanner.offset] == ',' {
				scanner.offset++
			}
			scanner.skipSpace()
		}
		scanner.offset++
	case first == '[':
		scanner.offset++
		scanner.skipSpace()
		for index := 0; scanner.text[scanner.offset] != ']'; index++ {
			scanner.value(pointer + "/" + strconv.Itoa(index))
			scanner.skipSpace()
			if scanner.text[scanner.offset] == ',' {
				scanner.offset++
			}
			scanner.skipSpace()
		}
		scanner.offset++
	case first == '"':
		start, end, decoded := scanner.string()
		scanner.scalars[pointer] = scalar{start: start, end: end, quoted: true, value: decoded}
	default:
		start := scanner.offset
		for scanner.offset < len(scanner.text) && !strings.ContainsRune(" \t\n\r,]}", rune(scanner.text[scanner.offset])) {
			scanner.offset++
		}
		if first == '-' || (first >= '0' && first <= '9') {
			scanner.scalars[pointer] = scalar{start: start, end: scanner.offset, value: string(scanner.text[start:scanner.offset])}
		}
	}
}
