package control

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// The Node service read a request target in three steps, and a route matches
// here only if it matched there:
//
//  1. Its HTTP adapter rebuilt the URL with the WHATWG parser, which resolves
//     "." and ".." segments (percent-encoded dots included) and percent-encodes
//     the characters a path may not hold. A backslash in the path was refused.
//  2. Its router matched templates against that path after decodeURI, which
//     leaves `%2F` and the other reserved escapes alone, so an encoded slash
//     stays inside its segment, and keeps `%25` as written.
//  3. A path parameter was then decoded once more with decodeURIComponent.
//
// A sequence that does not decode (invalid UTF-8) stays as written in both steps.

const hexDigits = "0123456789ABCDEF"

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func hexValue(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

// escapedInPath is the WHATWG path percent-encode set, over the bytes a request
// target can hold.
func escapedInPath(c byte) bool {
	return c <= 0x20 || c >= 0x7f || strings.IndexByte("\"<>`{}^", c) >= 0
}

func percentEncodePath(path string) string {
	clean := true
	for i := 0; i < len(path); i++ {
		if escapedInPath(path[i]) {
			clean = false

			break
		}
	}
	if clean {
		return path
	}

	var out strings.Builder
	for i := 0; i < len(path); i++ {
		c := path[i]
		if escapedInPath(c) {
			out.WriteByte('%')
			out.WriteByte(hexDigits[c>>4])
			out.WriteByte(hexDigits[c&0x0f])
		} else {
			out.WriteByte(c)
		}
	}

	return out.String()
}

func isSingleDot(segment string) bool {
	return segment == "." || strings.EqualFold(segment, "%2e")
}

func isDoubleDot(segment string) bool {
	switch strings.ToLower(segment) {
	case "..", ".%2e", "%2e.", "%2e%2e":
		return true
	}

	return false
}

// removeDotSegments resolves "." and ".." segments the way the WHATWG parser does.
func removeDotSegments(path string) string {
	if !strings.Contains(path, ".") && !strings.Contains(path, "%2") {
		return path
	}

	segments := strings.Split(strings.TrimPrefix(path, "/"), "/")
	kept := make([]string, 0, len(segments))
	for index, segment := range segments {
		last := index == len(segments)-1
		switch {
		case isDoubleDot(segment):
			if len(kept) > 0 {
				kept = kept[:len(kept)-1]
			}
			if last {
				kept = append(kept, "")
			}
		case isSingleDot(segment):
			if last {
				kept = append(kept, "")
			}
		default:
			kept = append(kept, segment)
		}
	}

	return "/" + strings.Join(kept, "/")
}

// uriReserved are the characters decodeURI leaves percent-encoded.
const uriReserved = ";/?:@&=+$,#"

// decodeURI decodes percent-escapes as JavaScript's decodeURI (reserved is
// uriReserved) or decodeURIComponent (reserved is "") does. It reports false
// where JavaScript throws: a malformed escape, or escapes that are not the
// UTF-8 encoding of one code point.
func decodeURI(text string, reserved string) (string, bool) {
	if !strings.Contains(text, "%") {
		return text, true
	}

	var out strings.Builder
	for i := 0; i < len(text); {
		if text[i] != '%' {
			out.WriteByte(text[i])
			i++

			continue
		}
		if i+2 >= len(text) || !isHexDigit(text[i+1]) || !isHexDigit(text[i+2]) {
			return "", false
		}

		first := hexValue(text[i+1])<<4 | hexValue(text[i+2])
		if first < 0x80 {
			if strings.IndexByte(reserved, first) >= 0 {
				out.WriteString(text[i : i+3])
			} else {
				out.WriteByte(first)
			}
			i += 3

			continue
		}

		var size int
		switch {
		case first&0xe0 == 0xc0:
			size = 2
		case first&0xf0 == 0xe0:
			size = 3
		case first&0xf8 == 0xf0:
			size = 4
		default:
			return "", false
		}
		if i+3*size > len(text) {
			return "", false
		}

		encoded := [utf8.UTFMax]byte{first}
		for k := 1; k < size; k++ {
			at := i + 3*k
			if text[at] != '%' || !isHexDigit(text[at+1]) || !isHexDigit(text[at+2]) {
				return "", false
			}
			encoded[k] = hexValue(text[at+1])<<4 | hexValue(text[at+2])
		}

		// DecodeRune refuses overlong forms, surrogates, and values past U+10FFFF.
		decoded, width := utf8.DecodeRune(encoded[:size])
		if decoded == utf8.RuneError || width != size {
			return "", false
		}
		out.WriteRune(decoded)
		i += 3 * size
	}

	return out.String(), true
}

var escapeRun = regexp.MustCompile(`(?:%[0-9A-Fa-f]{2})+`)

// tryDecode decodes the whole text, or, when that fails, every run of escapes
// that decodes on its own, leaving the rest as written.
func tryDecode(text string, decode func(string) (string, bool)) string {
	if decoded, ok := decode(text); ok {
		return decoded
	}

	return escapeRun.ReplaceAllStringFunc(text, func(run string) string {
		if decoded, ok := decode(run); ok {
			return decoded
		}

		return run
	})
}

// decodePathForRouting is decodeURI with every `%25` kept as written, so a
// percent sign a caller encoded is not decoded into the start of a new escape.
func decodePathForRouting(text string) (string, bool) {
	return decodeURI(strings.ReplaceAll(text, "%25", "%2525"), uriReserved)
}

func decodeComponent(text string) (string, bool) {
	return decodeURI(text, "")
}

// decodeParameter decodes one matched path parameter.
func decodeParameter(value string) string {
	return tryDecode(value, decodeComponent)
}

func wellFormedEscapes(path string) bool {
	for i := 0; i < len(path); i++ {
		if path[i] != '%' {
			continue
		}
		if i+2 >= len(path) || !isHexDigit(path[i+1]) || !isHexDigit(path[i+2]) {
			return false
		}
	}

	return true
}

// target is a request target the router can match.
type target struct {
	// pathname is the path as the WHATWG parser reports it: dot segments
	// resolved, escapes as the caller wrote them. A Location header echoes it.
	pathname string
	// routed is pathname decoded for matching against route templates.
	routed string
}

// resolveTarget reads the request target of an HTTP/1.1 request line. It
// reports false for a target the Node service answered 400 for: one that is
// not a path or an absolute http(s) URL, or whose path holds a backslash, a
// byte outside printable ASCII, or a malformed escape.
func resolveTarget(raw string) (target, bool) {
	path := raw
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		rest := raw[strings.Index(raw, "://")+3:]
		start := strings.IndexAny(rest, "/\\?#")
		if start < 0 {
			path = "/"
		} else {
			path = rest[start:]
		}
		if path[0] == '?' || path[0] == '#' {
			path = "/" + path
		}
	}
	if end := strings.IndexAny(path, "?#"); end >= 0 {
		path = path[:end]
	}
	if path == "" || path[0] != '/' {
		return target{}, false
	}

	for i := 0; i < len(path); i++ {
		if c := path[i]; c <= 0x20 || c >= 0x7f || c == '\\' {
			return target{}, false
		}
	}
	// The Node service tolerated a malformed escape and matched it literally.
	// net/http refuses such a request line before any handler runs, so the
	// router refuses it too rather than serve a path only a test could send.
	if !wellFormedEscapes(path) {
		return target{}, false
	}

	pathname := removeDotSegments(percentEncodePath(path))

	return target{pathname: pathname, routed: tryDecode(pathname, decodePathForRouting)}, true
}
