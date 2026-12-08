package protocol

import (
	"errors"
	"regexp"
	"strings"
)

// Source Resolver templates and references.
//
// A template is an HTTPS URL (or, for an s3 resolver, an object key) in which
// `{name}` stands for exactly one whole path segment or hostname label. A
// reference is the list of values for those placeholders, in the order they
// appear. This file owns the grammar for both, the expansion of a reference
// into a fetch location, and the Source ID a resolver source gets.

var (
	// identifierPattern is a Space or resolver identifier: lowercase, at most 64
	// characters, no leading or trailing separator.
	identifierPattern      = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9_-]{0,62}[a-z0-9])?$`)
	placeholderNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	placeholderPattern     = regexp.MustCompile(`^\{([a-z][a-z0-9_]{0,31})\}$`)
	referenceSegment       = regexp.MustCompile(`^[A-Za-z0-9._-]{1,512}$`)
	// hostLabelPattern tolerates `_` because existing UploadThing ids use it.
	hostLabelPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,63}$`)
	// literalSegmentPattern is a literal path or key segment: unreserved characters only.
	literalSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
)

// IsIdentifier reports a well-formed Space or resolver identifier.
func IsIdentifier(value string) bool { return identifierPattern.MatchString(value) }

// IsPlaceholderName reports a well-formed placeholder name.
func IsPlaceholderName(name string) bool { return placeholderNamePattern.MatchString(name) }

func isDotSegment(value string) bool { return value == "." || value == ".." }

// IsReferenceSegment reports one decoded reference segment: never `.` or `..`,
// which the grammar cannot produce.
func IsReferenceSegment(value string) bool {
	return !isDotSegment(value) && referenceSegment.MatchString(value)
}

// IsHostLabel reports a hostname label a placeholder may take.
func IsHostLabel(value string) bool { return hostLabelPattern.MatchString(value) }

func isLiteralSegment(value string) bool {
	return !isDotSegment(value) && literalSegmentPattern.MatchString(value)
}

// TemplatePart is one hostname label, path segment, or key segment of a
// template: a literal, or a placeholder when Placeholder is true.
type TemplatePart struct {
	Placeholder bool
	// Value is the literal text, or the placeholder's name.
	Value string
}

// URLTemplate is a parsed template resolver URL.
type URLTemplate struct {
	HostLabels   []TemplatePart
	PathSegments []TemplatePart
	// Placeholders are the names in order of appearance: hostname first, then path.
	Placeholders []string
	// HostPlaceholder is the placeholder in the hostname, "" when there is none.
	HostPlaceholder string
}

// KeyTemplate is a parsed s3 resolver key template.
type KeyTemplate struct {
	Segments     []TemplatePart
	Placeholders []string
}

// TemplateError is the first violation in a resolver template. Its message is
// written for the operator who typed the template.
type TemplateError struct{ Message string }

func (err *TemplateError) Error() string { return err.Message }

func templateError(message string) error { return &TemplateError{Message: message} }

func templatePart(raw string, literal func(string) bool, where string) (TemplatePart, error) {
	if match := placeholderPattern.FindStringSubmatch(raw); match != nil {
		return TemplatePart{Placeholder: true, Value: match[1]}, nil
	}
	if strings.ContainsAny(raw, "{}") {
		return TemplatePart{}, templateError("a placeholder must be one whole " + where)
	}
	if !literal(raw) {
		return TemplatePart{}, templateError("a literal " + where + " contains unsupported characters")
	}

	return TemplatePart{Value: raw}, nil
}

func templateParts(raw []string, literal func(string) bool, where string) ([]TemplatePart, error) {
	parts := make([]TemplatePart, 0, len(raw))
	for _, item := range raw {
		part, err := templatePart(item, literal, where)
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}

	return parts, nil
}

func placeholderNames(parts []TemplatePart) ([]string, error) {
	names := []string{}
	for _, part := range parts {
		if !part.Placeholder {
			continue
		}
		if contains(names, part.Value) {
			return nil, templateError("placeholder {" + part.Value + "} appears more than once")
		}
		names = append(names, part.Value)
	}

	return names, nil
}

// ParseURLTemplate parses a template resolver URL. The error is a
// *TemplateError naming the first violation.
func ParseURLTemplate(url string) (URLTemplate, error) {
	const scheme = "https://"
	if !strings.HasPrefix(url, scheme) {
		return URLTemplate{}, templateError("a resolver template must start with https://")
	}
	if strings.ContainsAny(url, "?#@") {
		return URLTemplate{}, templateError("a resolver template cannot contain credentials, a query, or a fragment")
	}

	host, path, _ := strings.Cut(url[len(scheme):], "/")
	if host == "" {
		return URLTemplate{}, templateError("a resolver template needs a hostname")
	}

	hostLabels, err := templateParts(strings.Split(host, "."), IsHostLabel, "hostname label")
	if err != nil {
		return URLTemplate{}, err
	}
	hostPlaceholders, err := placeholderNames(hostLabels)
	if err != nil {
		return URLTemplate{}, err
	}
	if len(hostPlaceholders) > 1 {
		return URLTemplate{}, templateError("at most one placeholder may sit in the hostname")
	}

	pathSegments := []TemplatePart{}
	if path != "" {
		pathSegments, err = templateParts(strings.Split(path, "/"), isLiteralSegment, "path segment")
		if err != nil {
			return URLTemplate{}, err
		}
	}
	pathPlaceholders, err := placeholderNames(pathSegments)
	if err != nil {
		return URLTemplate{}, err
	}

	placeholders := append(append([]string{}, hostPlaceholders...), pathPlaceholders...)
	for index, name := range placeholders {
		if contains(placeholders[:index], name) {
			return URLTemplate{}, templateError("a placeholder name appears more than once")
		}
	}
	if len(placeholders) == 0 {
		return URLTemplate{}, templateError("a resolver template needs at least one placeholder")
	}

	template := URLTemplate{HostLabels: hostLabels, PathSegments: pathSegments, Placeholders: placeholders}
	if len(hostPlaceholders) == 1 {
		template.HostPlaceholder = hostPlaceholders[0]
	}

	return template, nil
}

// ParseKeyTemplate parses an s3 key template: `/`-separated segments, no
// leading or trailing slash, at least one placeholder.
func ParseKeyTemplate(keyTemplate string) (KeyTemplate, error) {
	if keyTemplate == "" || strings.HasPrefix(keyTemplate, "/") || strings.HasSuffix(keyTemplate, "/") {
		return KeyTemplate{}, templateError("a key template cannot be empty or start or end with /")
	}

	segments, err := templateParts(strings.Split(keyTemplate, "/"), isLiteralSegment, "key segment")
	if err != nil {
		return KeyTemplate{}, err
	}
	placeholders, err := placeholderNames(segments)
	if err != nil {
		return KeyTemplate{}, err
	}
	if len(placeholders) == 0 {
		return KeyTemplate{}, templateError("a key template needs at least one placeholder")
	}

	return KeyTemplate{Segments: segments, Placeholders: placeholders}, nil
}

// ResolverPlaceholders lists the placeholder names a resolver's reference must
// supply, in order. A retired uploadthing resolver takes the v1 `project/file` pair.
func ResolverPlaceholders(resolver Resolver) ([]string, error) {
	switch resolver.Type {
	case ResolverTemplate:
		template, err := ParseURLTemplate(resolver.URL)

		return template.Placeholders, err
	case ResolverS3:
		template, err := ParseKeyTemplate(resolver.KeyTemplate)

		return template.Placeholders, err
	default:
		return []string{"project", "file"}, nil
	}
}

// SourceReference is a reference a resolver accepts, with the Source ID it names.
type SourceReference struct {
	SourceID string
	// Values holds one value per placeholder, in placeholder order.
	Values []string
}

// ResolverSourceID is the Source ID of a resolver source: the resolver ID and
// the reference values joined by `/`.
func ResolverSourceID(resolverID string, values []string) string {
	return resolverID + "/" + strings.Join(values, "/")
}

func allowedValues(resolver Resolver, name string) ([]string, bool) {
	switch resolver.Type {
	case ResolverTemplate:
		placeholder, _ := resolver.PlaceholderNamed(name)

		return placeholder.Allowed, placeholder.Allowed != nil
	case ResolverUploadThing:
		return resolver.AllowedProjectIDs, name == "project"
	default:
		return nil, false
	}
}

// ParseSourceReference checks decoded reference segments against a resolver:
// the segment count equals the placeholder count, every segment is in the
// reference grammar, and a placeholder with an allowed list gets one of its
// values. It reports false for anything else so callers answer one uniform 404.
func ParseSourceReference(resolver Resolver, segments []string) (SourceReference, bool) {
	placeholders, err := ResolverPlaceholders(resolver)
	if err != nil || len(segments) != len(placeholders) {
		return SourceReference{}, false
	}

	for index, name := range placeholders {
		value := segments[index]
		if !IsReferenceSegment(value) {
			return SourceReference{}, false
		}
		if allowed, restricted := allowedValues(resolver, name); restricted && !contains(allowed, value) {
			return SourceReference{}, false
		}
	}

	return SourceReference{SourceID: ResolverSourceID(resolver.ID, segments), Values: segments}, true
}

// EncodeURIComponent percent-encodes text as JavaScript's encodeURIComponent
// does: every byte except unreserved characters and `!*'()`.
func EncodeURIComponent(text string) string {
	return percentEncode(text, func(c byte) bool {
		unreserved := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'

		return !unreserved && strings.IndexByte("-_.!~*'()", c) < 0
	})
}

func identity(value string) string { return value }

var errWrongSegmentCount = templateError("the reference has the wrong number of segments")

func valuesByName(placeholders []string, values []string) (map[string]string, error) {
	if len(values) != len(placeholders) {
		return nil, errWrongSegmentCount
	}

	named := make(map[string]string, len(placeholders))
	for index, name := range placeholders {
		named[name] = values[index]
	}

	return named, nil
}

func substitute(parts []TemplatePart, values map[string]string, encode func(string) string) []string {
	out := make([]string, len(parts))
	for index, part := range parts {
		if part.Placeholder {
			out[index] = encode(values[part.Value])
		} else {
			out[index] = part.Value
		}
	}

	return out
}

// ExpandPublicResolver is the fetch location of a resolver that needs no
// credential: a template, or the retired uploadthing kind, which is the
// template `https://{project}.ufs.sh/f/{file}` with its project allowlist.
// Hostname values are inserted as labels; path values are percent-encoded once.
func ExpandPublicResolver(resolver Resolver, values []string) (string, error) {
	switch resolver.Type {
	case ResolverTemplate:
		template, err := ParseURLTemplate(resolver.URL)
		if err != nil {
			return "", err
		}
		named, err := valuesByName(template.Placeholders, values)
		if err != nil {
			return "", err
		}

		host := strings.Join(substitute(template.HostLabels, named, identity), ".")
		path := strings.Join(substitute(template.PathSegments, named, EncodeURIComponent), "/")

		return "https://" + host + "/" + path, nil
	case ResolverUploadThing:
		named, err := valuesByName([]string{"project", "file"}, values)
		if err != nil {
			return "", err
		}

		return "https://" + named["project"] + ".ufs.sh/f/" + EncodeURIComponent(named["file"]), nil
	default:
		return "", errors.New("an s3 resolver has no public location")
	}
}

// S3ObjectLocation is where an s3 resolver's object lives for one reference, before signing.
type S3ObjectLocation struct {
	// Key is the object key inside the bucket, unencoded.
	Key string
	// URL is the unsigned HTTPS URL of the object under the resolver's addressing style.
	URL string
}

// endpointHost is the host, with any port, of a canonical HTTPS origin.
func endpointHost(endpoint string) string { return strings.TrimPrefix(endpoint, "https://") }

// ExpandS3Resolver is the object an s3 resolver names for one reference.
func ExpandS3Resolver(resolver Resolver, values []string) (S3ObjectLocation, error) {
	template, err := ParseKeyTemplate(resolver.KeyTemplate)
	if err != nil {
		return S3ObjectLocation{}, err
	}
	named, err := valuesByName(template.Placeholders, values)
	if err != nil {
		return S3ObjectLocation{}, err
	}

	keySegments := substitute(template.Segments, named, identity)
	encoded := make([]string, len(keySegments))
	for index, segment := range keySegments {
		encoded[index] = EncodeURIComponent(segment)
	}
	encodedKey := strings.Join(encoded, "/")

	location := S3ObjectLocation{Key: strings.Join(keySegments, "/")}
	if resolver.PathStyle {
		location.URL = resolver.Endpoint + "/" + EncodeURIComponent(resolver.Bucket) + "/" + encodedKey
	} else {
		location.URL = "https://" + resolver.Bucket + "." + endpointHost(resolver.Endpoint) + "/" + encodedKey
	}

	return location, nil
}

// literalPathPrefix is the literal part of a template path: every segment
// before the first placeholder, as a URL path. A reference segment never
// contains `/`, so a location a resolver produces always sits under this
// prefix; an allowlist rule that covers the prefix covers every expansion.
func literalPathPrefix(parts []TemplatePart) string {
	literal := []string{}
	for _, part := range parts {
		if part.Placeholder {
			break
		}
		literal = append(literal, part.Value)
	}

	return "/" + strings.Join(literal, "/")
}

// ResolverOriginPrefixes lists every origin-and-prefix shape a resolver can
// produce: one per allowed value of a hostname placeholder, with the literal
// path before the first path placeholder. Checking these against the allowlist
// proves every expansion is inside it without guessing at reference values.
func ResolverOriginPrefixes(resolver Resolver) ([]string, error) {
	switch resolver.Type {
	case ResolverTemplate:
		template, err := ParseURLTemplate(resolver.URL)
		if err != nil {
			return nil, err
		}

		path := literalPathPrefix(template.PathSegments)
		hostValues := []string{""}
		if template.HostPlaceholder != "" {
			placeholder, _ := resolver.PlaceholderNamed(template.HostPlaceholder)
			hostValues = placeholder.Allowed
		}

		prefixes := make([]string, 0, len(hostValues))
		for _, hostValue := range hostValues {
			labels := make([]string, len(template.HostLabels))
			for index, label := range template.HostLabels {
				if label.Placeholder {
					labels[index] = hostValue
				} else {
					labels[index] = label.Value
				}
			}
			prefixes = append(prefixes, "https://"+strings.Join(labels, ".")+path)
		}

		return prefixes, nil
	case ResolverS3:
		template, err := ParseKeyTemplate(resolver.KeyTemplate)
		if err != nil {
			return nil, err
		}

		keyPrefix := literalPathPrefix(template.Segments)
		if resolver.PathStyle {
			if keyPrefix == "/" {
				keyPrefix = ""
			}

			return []string{resolver.Endpoint + "/" + EncodeURIComponent(resolver.Bucket) + keyPrefix}, nil
		}

		return []string{"https://" + resolver.Bucket + "." + endpointHost(resolver.Endpoint) + keyPrefix}, nil
	default:
		prefixes := make([]string, 0, len(resolver.AllowedProjectIDs))
		for _, projectID := range resolver.AllowedProjectIDs {
			prefixes = append(prefixes, "https://"+projectID+".ufs.sh/f")
		}

		return prefixes, nil
	}
}

// ValidateResolverOrigins fails for the first origin prefix a resolver can
// produce outside the Space's allowed origins.
func ValidateResolverOrigins(resolver Resolver, rules []SourceOriginRule) error {
	prefixes, err := ResolverOriginPrefixes(resolver)
	if err != nil {
		return err
	}
	for _, prefix := range prefixes {
		if _, err := ValidateSourceLocator(prefix, rules); err != nil {
			return err
		}
	}

	return nil
}
