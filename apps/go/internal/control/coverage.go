package control

import (
	"sort"
	"strings"

	"shutter/internal/protocol"
)

// DeploymentCoverage compares what imgproxy is configured to fetch with what
// the active Spaces need it to fetch.
type DeploymentCoverage struct {
	// DerivedValue is the IMGPROXY_ALLOWED_SOURCES value that covers everything required.
	DerivedValue string `json:"derivedValue"`
	// Uncovered lists the required prefixes the configured value does not cover.
	Uncovered []string `json:"uncovered"`
	// MediaStoreSource is the Media Store prefix counted in both fields, when
	// the deployment has one.
	MediaStoreSource string `json:"mediaStoreSource,omitempty"`
}

// CoverageSpace is the part of a Space that deployment coverage reads.
type CoverageSpace struct {
	Active               bool
	AllowedSourceOrigins []protocol.SourceOriginRule
}

// SourceOriginPrefix is the `origin[/path-prefix]` form of one allowed-source
// rule, as imgproxy and the admin pages show it.
func SourceOriginPrefix(rule protocol.SourceOriginRule) string {
	prefix := protocol.NormalizeSourceOriginPathPrefix(rule.PathPrefix)
	if prefix == "/" {
		return rule.Origin
	}

	return rule.Origin + prefix
}

// normalizedPrefix reads one configured or derived prefix as an HTTPS URL
// without a query or fragment and returns its origin and path, without a
// trailing slash. It reports false for anything else.
func normalizedPrefix(value string) (string, bool) {
	trimmed := strings.TrimRight(strings.TrimFunc(value, jsWhitespace), "/")
	if trimmed == "" {
		return "", false
	}

	const scheme = "https://"
	if len(trimmed) < len(scheme) || !strings.EqualFold(trimmed[:len(scheme)], scheme) {
		return "", false
	}

	rest := trimmed[len(scheme):]
	authority, remainder := rest, ""
	if end := strings.IndexAny(rest, "/\\?#"); end >= 0 {
		authority, remainder = rest[:end], rest[end:]
	}
	origin, ok := protocol.ParseHTTPSOrigin(scheme + authority)
	if !ok {
		return "", false
	}

	// An empty query or fragment (`.../x?`, `.../x#`) is no query or fragment.
	path, fragment, _ := strings.Cut(remainder, "#")
	path, query, _ := strings.Cut(path, "?")
	if fragment != "" || query != "" {
		return "", false
	}
	for i := 0; i < len(path); i++ {
		if path[i] >= 0x80 {
			return "", false
		}
	}

	path = removeDotSegments(percentEncodePath(strings.ReplaceAll(path, "\\", "/")))
	if path == "" || path == "/" {
		return origin, true
	}

	return origin + strings.TrimRight(path, "/"), true
}

func covers(configured string, required string) bool {
	return required == configured || strings.HasPrefix(required, configured+"/")
}

// Coverage derives what imgproxy must allow: every active Space origin and,
// when given, the Media Store prefix Master Previews are read from. Each
// derived entry ends in a slash because imgproxy matches plain string
// prefixes; without it `https://a.example` would also admit
// `https://a.example.evil.test`. configured is the IMGPROXY_ALLOWED_SOURCES
// value in use; mediaStoreSource is "" when the deployment has no Media Store.
func Coverage(spaces []CoverageSpace, configured string, mediaStoreSource string) DeploymentCoverage {
	mediaStore, hasMediaStore := "", false
	if mediaStoreSource != "" {
		mediaStore, hasMediaStore = normalizedPrefix(mediaStoreSource)
	}

	seen := map[string]struct{}{}
	required := []string{}
	need := func(prefix string) {
		if _, repeated := seen[prefix]; !repeated {
			seen[prefix] = struct{}{}
			required = append(required, prefix)
		}
	}
	for _, space := range spaces {
		if !space.Active {
			continue
		}
		for _, rule := range space.AllowedSourceOrigins {
			need(SourceOriginPrefix(rule))
		}
	}
	if hasMediaStore {
		need(mediaStore)
	}
	// Prefixes are ASCII, so byte order is the order JavaScript sorts them in.
	sort.Strings(required)

	allowed := []string{}
	for _, entry := range strings.Split(configured, ",") {
		if prefix, ok := normalizedPrefix(entry); ok {
			allowed = append(allowed, prefix)
		}
	}

	coverage := DeploymentCoverage{Uncovered: []string{}}
	derived := make([]string, len(required))
	for index, prefix := range required {
		derived[index] = prefix + "/"

		covered := false
		for _, candidate := range allowed {
			if covers(candidate, prefix) {
				covered = true

				break
			}
		}
		if !covered {
			coverage.Uncovered = append(coverage.Uncovered, prefix)
		}
	}
	coverage.DerivedValue = strings.Join(derived, ",")
	if hasMediaStore {
		coverage.MediaStoreSource = mediaStore
	}

	return coverage
}
