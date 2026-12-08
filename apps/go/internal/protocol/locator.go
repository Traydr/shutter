package protocol

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
)

// SourceOriginRule allows Source Locators under one HTTPS origin, optionally
// narrowed to a path prefix.
type SourceOriginRule struct {
	// Origin is the canonical HTTPS origin, such as "https://uploads.example.com".
	Origin string `json:"origin"`
	// PathPrefix is the normalized prefix, or "" when the whole origin is allowed.
	PathPrefix string `json:"pathPrefix,omitempty"`
}

// ErrLocatorNotAllowed reports a Source Locator that is malformed or outside the allowlist.
var ErrLocatorNotAllowed = errors.New("source locator is not allowlisted")

// httpsURL is an HTTPS URL in the form the WHATWG URL parser serializes it,
// which is the form the TypeScript services compare and fetch.
type httpsURL struct {
	// host is lowercase and carries ":port" unless the port is 443.
	host     string
	path     string
	query    string
	hasQuery bool
}

func (parsed httpsURL) String() string {
	var out strings.Builder
	out.WriteString("https://")
	out.WriteString(parsed.host)
	out.WriteString(parsed.path)
	if parsed.hasQuery {
		out.WriteByte('?')
		out.WriteString(parsed.query)
	}

	return out.String()
}

const upperHex = "0123456789ABCDEF"

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// percentEncode writes every byte of value, escaping those for which escape reports true.
func percentEncode(value string, escape func(byte) bool) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if escape(c) {
			out.WriteByte('%')
			out.WriteByte(upperHex[c>>4])
			out.WriteByte(upperHex[c&0x0f])
		} else {
			out.WriteByte(c)
		}
	}

	return out.String()
}

// The WHATWG path and special-query percent-encode sets.
func escapedInPath(c byte) bool {
	return c <= 0x20 || c >= 0x7f || strings.IndexByte("\"<>`{}^", c) >= 0
}

func escapedInQuery(c byte) bool {
	return c <= 0x20 || c >= 0x7f || strings.IndexByte("\"<>'", c) >= 0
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

// removeDotSegments resolves "." and ".." segments the way the WHATWG parser
// does, percent-encoded dots included, so the allowlist sees the path a server would.
func removeDotSegments(path string) string {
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

func validPercentEscapes(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] != '%' {
			continue
		}
		if i+2 >= len(value) || !isHex(value[i+1]) || !isHex(value[i+2]) {
			return false
		}
	}

	return true
}

func allDigits(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}

	return value != ""
}

// endsInNumber reports a host the WHATWG parser reads as an IPv4 address: one
// whose last label, before an optional trailing dot, is decimal or `0x` hex.
func endsInNumber(host string) bool {
	last := strings.TrimSuffix(host, ".")
	if dot := strings.LastIndexByte(last, '.'); dot >= 0 {
		last = last[dot+1:]
	}
	if allDigits(last) {
		return true
	}

	hex, found := strings.CutPrefix(last, "0x")
	if !found {
		return false
	}
	for i := 0; i < len(hex); i++ {
		if !isHex(hex[i]) {
			return false
		}
	}

	return true
}

// canonicalIPv4 reports the one spelling of an IPv4 address the WHATWG parser
// leaves unchanged: four decimal parts, each at most 255, with no leading zero.
// It reads every other spelling (`127.1`, `0x7f.0.0.1`, `010.0.0.1`) as some
// address too, and serializes that address canonically.
func canonicalIPv4(host string) bool {
	parts := strings.Split(host, ".")
	if len(parts) != 4 {
		return false
	}
	for _, part := range parts {
		if !allDigits(part) || len(part) > 3 || len(part) > 1 && part[0] == '0' {
			return false
		}
		if number, _ := strconv.Atoi(part); number > 255 {
			return false
		}
	}

	return true
}

func parseHost(authority string) (string, bool) {
	host, port := authority, ""
	if colon := strings.LastIndexByte(authority, ':'); colon >= 0 {
		host, port = authority[:colon], authority[colon+1:]
	}
	if host == "" {
		return "", false
	}

	host = strings.ToLower(host)
	for i := 0; i < len(host); i++ {
		c := host[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '.' && c != '_' {
			return "", false
		}
	}

	if endsInNumber(host) && !canonicalIPv4(host) {
		return "", false
	}

	if port == "" {
		return host, true
	}

	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return "", false
		}
	}

	number, err := strconv.ParseUint(port, 10, 32)
	if err != nil || number > 65535 {
		return "", false
	}
	if number == 443 {
		return host, true
	}

	return host + ":" + strconv.FormatUint(number, 10), true
}

// parseHTTPSURL parses an absolute HTTPS URL without credentials or a fragment
// and normalizes it as the WHATWG URL parser would. It accepts a strict subset
// of what that parser accepts: anything it cannot be sure to read the same way
// (credentials, IPv6 literals, shorthand IPv4, invalid escapes) is refused, so
// this port can refuse a locator the TypeScript services allow but never the reverse.
func parseHTTPSURL(raw string) (httpsURL, bool) {
	cleaned := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}

		return r
	}, raw)
	cleaned = strings.TrimFunc(cleaned, func(r rune) bool { return r <= 0x20 })

	const scheme = "https://"
	if len(cleaned) < len(scheme) || !strings.EqualFold(cleaned[:len(scheme)], scheme) {
		return httpsURL{}, false
	}

	rest := cleaned[len(scheme):]
	authority, remainder := rest, ""
	if end := strings.IndexAny(rest, "/\\?#"); end >= 0 {
		authority, remainder = rest[:end], rest[end:]
	}
	if strings.ContainsRune(authority, '@') {
		return httpsURL{}, false
	}

	host, ok := parseHost(authority)
	if !ok {
		return httpsURL{}, false
	}

	if hash := strings.IndexByte(remainder, '#'); hash >= 0 {
		if hash != len(remainder)-1 {
			return httpsURL{}, false
		}
		remainder = remainder[:hash]
	}

	parsed := httpsURL{host: host}
	path := remainder
	if question := strings.IndexByte(remainder, '?'); question >= 0 {
		path = remainder[:question]
		parsed.query = percentEncode(remainder[question+1:], escapedInQuery)
		parsed.hasQuery = true
	}

	path = strings.ReplaceAll(path, "\\", "/")
	if path == "" {
		path = "/"
	}
	if !validPercentEscapes(path) {
		return httpsURL{}, false
	}
	parsed.path = removeDotSegments(percentEncode(path, escapedInPath))

	return parsed, true
}

// ParseHTTPSOrigin reads an HTTPS origin without credentials, a path, a query,
// or a fragment, and returns it in canonical form: lowercase host, no default port.
func ParseHTTPSOrigin(raw string) (string, bool) {
	parsed, ok := parseHTTPSURL(raw)
	if !ok || parsed.path != "/" || parsed.query != "" {
		return "", false
	}

	return "https://" + parsed.host, true
}

// NormalizeSourceOriginPathPrefix is the one canonical Source Origin path-prefix
// form: "/" is the root prefix, every other prefix keeps its leading "/" and
// loses trailing "/" runs.
func NormalizeSourceOriginPathPrefix(pathPrefix string) string {
	rooted := pathPrefix
	if !strings.HasPrefix(rooted, "/") {
		rooted = "/" + rooted
	}

	trimmed := strings.TrimRight(rooted, "/")
	if trimmed == "" {
		return "/"
	}

	return trimmed
}

func allowedBy(rule SourceOriginRule, locator httpsURL) bool {
	origin, ok := parseHTTPSURL(rule.Origin)
	if !ok || origin.host != locator.host || origin.path != "/" || origin.query != "" {
		return false
	}

	prefix := NormalizeSourceOriginPathPrefix(rule.PathPrefix)

	return prefix == "/" || locator.path == prefix || strings.HasPrefix(locator.path, prefix+"/")
}

// ValidateSourceLocator accepts a Source Locator only when it is an absolute
// HTTPS URL without credentials or a fragment under one of the allowed origins,
// and returns it normalized, ready to request.
func ValidateSourceLocator(locator string, rules []SourceOriginRule) (*url.URL, error) {
	if len(locator) > SourceLocatorMaxBytes {
		return nil, ErrLocatorNotAllowed
	}

	parsed, ok := parseHTTPSURL(locator)
	if !ok {
		return nil, ErrLocatorNotAllowed
	}

	allowed := false
	for _, rule := range rules {
		if allowedBy(rule, parsed) {
			allowed = true

			break
		}
	}
	if !allowed {
		return nil, ErrLocatorNotAllowed
	}

	// net/url must send exactly the path the allowlist approved.
	target, err := url.Parse(parsed.String())
	if err != nil || target.EscapedPath() != parsed.path || target.RawQuery != parsed.query {
		return nil, ErrLocatorNotAllowed
	}
	target.ForceQuery = parsed.hasQuery && parsed.query == ""

	return target, nil
}

// ResolveRedirect resolves a redirect's Location against the URL that answered
// and re-checks the allowlist. A Location this port cannot be sure to read as a
// browser would is refused.
func ResolveRedirect(current *url.URL, location string, rules []SourceOriginRule) (*url.URL, error) {
	for i := 0; i < len(location); i++ {
		if c := location[i]; c <= 0x20 || c >= 0x7f || c == '\\' {
			return nil, ErrLocatorNotAllowed
		}
	}

	reference, err := url.Parse(location)
	if err != nil {
		return nil, ErrLocatorNotAllowed
	}
	// "///host/path" names a host to a browser and a path to net/url.
	if strings.HasPrefix(location, "//") && reference.Host == "" {
		return nil, ErrLocatorNotAllowed
	}

	return ValidateSourceLocator(current.ResolveReference(reference).String(), rules)
}
