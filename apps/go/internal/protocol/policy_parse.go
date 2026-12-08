package protocol

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"shutter/internal/schema"
)

// PolicyError is the first thing wrong with a Space policy, source allowlist,
// or resolver. Its message is written for the operator who supplied the value.
type PolicyError struct{ Message string }

func (err *PolicyError) Error() string { return err.Message }

var (
	projectIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	bucketNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	ipAddressPattern  = regexp.MustCompile(`^\d{1,3}(?:\.\d{1,3}){3}$`)
)

// identifierSource is the JavaScript literal of identifierPattern.
const identifierSource = `/^[a-z0-9](?:[a-z0-9_-]{0,62}[a-z0-9])?$/u`

// IsBucketName applies the general-purpose S3 bucket naming rules: 3 to 63
// characters, no `..`, and not an IP address.
func IsBucketName(value string) bool {
	return bucketNamePattern.MatchString(value) && !strings.Contains(value, "..") && !ipAddressPattern.MatchString(value)
}

func readIdentifier(parse *schema.Parse, value schema.Value, path schema.Path, name string) string {
	message := name + " must be a lowercase identifier"
	text := parse.String(value, path, message)
	parse.Matches(text, path, schema.Pattern{Expression: identifierPattern, Source: identifierSource}, message)

	return text
}

func unique(values []string) bool {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, repeated := seen[value]; repeated {
			return false
		}
		seen[value] = struct{}{}
	}

	return true
}

func readSourceOriginRule(parse *schema.Parse, value schema.Value, path schema.Path) SourceOriginRule {
	fields := parse.Object(value, path, "allowedSourceOrigins[] contains missing or unknown fields")
	rawOrigin := parse.String(fields.Get("origin"), fields.At("origin"), "allowedSourceOrigins[].origin must be a string")
	pathPrefix, hasPrefix := parse.OptionalString(
		fields.Get("pathPrefix"), fields.At("pathPrefix"), "allowedSourceOrigins[].pathPrefix must be an absolute URL path",
	)
	fields.Strict()
	if parse.Failed() {
		return SourceOriginRule{}
	}

	origin, ok := ParseHTTPSOrigin(rawOrigin)
	if !ok {
		parse.Custom(path, "allowedSourceOrigins[].origin must be an HTTPS origin without credentials, a path, a query, or a fragment")

		return SourceOriginRule{}
	}
	if !hasPrefix {
		return SourceOriginRule{Origin: origin}
	}
	if !strings.HasPrefix(pathPrefix, "/") || strings.ContainsAny(pathPrefix, "?#,") {
		parse.Custom(path, "allowedSourceOrigins[].pathPrefix must be an absolute URL path")

		return SourceOriginRule{}
	}

	normalized := NormalizeSourceOriginPathPrefix(pathPrefix)
	if normalized == "/" {
		return SourceOriginRule{Origin: origin}
	}

	return SourceOriginRule{Origin: origin, PathPrefix: normalized}
}

// ReadSourceOriginRules reads a Source Origin allowlist at path inside a larger
// document, for wire schemas that carry one.
func ReadSourceOriginRules(parse *schema.Parse, value schema.Value, path schema.Path) []SourceOriginRule {
	const empty = "allowedSourceOrigins must not be empty"

	items := parse.Array(value, path, empty)
	rules := make([]SourceOriginRule, 0, len(items))
	for index, item := range items {
		rules = append(rules, readSourceOriginRule(parse, item, path.At(index)))
	}
	parse.MinItems(len(items), path, 1, empty)
	if parse.Failed() {
		return nil
	}

	identities := make([]string, len(rules))
	for index, rule := range rules {
		identities[index] = rule.Origin + NormalizeSourceOriginPathPrefix(rule.PathPrefix)
	}
	if !unique(identities) {
		parse.Custom(path, "allowedSourceOrigins must be unique")

		return nil
	}

	return rules
}

func readUploadThingResolver(parse *schema.Parse, fields *schema.Fields) Resolver {
	const (
		invalid = "resolvers[].allowedProjectIds[] is not valid"
		empty   = "resolvers[].allowedProjectIds must not be empty"
	)

	resolver := Resolver{Type: ResolverUploadThing}
	resolver.ID = readIdentifier(parse, fields.Get("id"), fields.At("id"), "resolvers[].id")
	fields.Get("type")

	path := fields.At("allowedProjectIds")
	items := parse.Array(fields.Get("allowedProjectIds"), path, empty)
	resolver.AllowedProjectIDs = make([]string, 0, len(items))
	for index, item := range items {
		projectID := parse.String(item, path.At(index), invalid)
		parse.Matches(projectID, path.At(index), schema.Pattern{Expression: projectIDPattern}, invalid)
		resolver.AllowedProjectIDs = append(resolver.AllowedProjectIDs, projectID)
	}
	parse.MinItems(len(items), path, 1, empty)
	if !parse.Failed() && !unique(resolver.AllowedProjectIDs) {
		parse.Custom(path, "resolvers[].allowedProjectIds must be unique")
	}
	fields.Strict()

	return resolver
}

// readPlaceholderPolicy reads one placeholder's policy. The list is nil when
// the placeholder takes any reference segment.
func readPlaceholderPolicy(parse *schema.Parse, value schema.Value, path schema.Path) []string {
	fields := parse.Object(value, path, "resolvers[].placeholders[] contains unknown fields")

	var allowed []string
	if raw := fields.Get("allowed"); raw.Kind != schema.Undefined {
		allowedPath := fields.At("allowed")
		items := parse.Array(raw, allowedPath, "resolvers[].placeholders[].allowed must be an array")
		allowed = make([]string, 0, len(items))
		for index, item := range items {
			allowed = append(allowed, parse.String(item, allowedPath.At(index), "resolvers[].placeholders[].allowed[] must be a string"))
		}
		parse.MinItems(len(items), allowedPath, 1, "resolvers[].placeholders[].allowed must not be empty")
		if !parse.Failed() && !unique(allowed) {
			parse.Custom(allowedPath, "resolvers[].placeholders[].allowed must be unique")
		}
	}
	fields.Strict()

	return allowed
}

func every(values []string, accepts func(string) bool) bool {
	for _, value := range values {
		if !accepts(value) {
			return false
		}
	}

	return true
}

func readTemplateResolver(parse *schema.Parse, fields *schema.Fields, path schema.Path) Resolver {
	const mismatch = "resolvers[].placeholders must name exactly the placeholders in the url"

	resolver := Resolver{Type: ResolverTemplate}
	resolver.ID = readIdentifier(parse, fields.Get("id"), fields.At("id"), "resolvers[].id")
	fields.Get("type")
	resolver.URL = parse.String(fields.Get("url"), fields.At("url"), "resolvers[].url must be a string")

	placeholdersPath := fields.At("placeholders")
	rawPlaceholders := fields.Get("placeholders")
	names := parse.Record(rawPlaceholders, placeholdersPath, "resolvers[].placeholders must be an object")
	allowedByName := make(map[string][]string, len(names))
	for _, name := range names {
		allowedByName[name] = readPlaceholderPolicy(parse, rawPlaceholders.Field(name), placeholdersPath.At(name))
	}
	fields.Strict()
	if parse.Failed() {
		return Resolver{}
	}

	template, err := ParseURLTemplate(resolver.URL)
	if err != nil {
		message := "resolvers[].url is not a valid template"
		var violation *TemplateError
		if errors.As(err, &violation) {
			message = "resolvers[].url: " + violation.Message
		}
		parse.Custom(path, message)

		return Resolver{}
	}

	if len(names) != len(template.Placeholders) || !every(names, func(name string) bool { return contains(template.Placeholders, name) }) {
		parse.Custom(path, mismatch)

		return Resolver{}
	}

	resolver.Placeholders = make([]Placeholder, 0, len(template.Placeholders))
	for _, name := range template.Placeholders {
		allowed := allowedByName[name]
		if name == template.HostPlaceholder {
			if allowed == nil {
				parse.Custom(path, "a hostname placeholder must list its allowed values")

				return Resolver{}
			}
			if !every(allowed, IsHostLabel) {
				parse.Custom(path, "a hostname placeholder value must be a hostname label")

				return Resolver{}
			}
		} else if allowed != nil && !every(allowed, IsReferenceSegment) {
			parse.Custom(path, "a placeholder value must be a reference segment")

			return Resolver{}
		}
		resolver.Placeholders = append(resolver.Placeholders, Placeholder{Name: name, Allowed: allowed})
	}

	return resolver
}

func readS3Resolver(parse *schema.Parse, fields *schema.Fields, path schema.Path) Resolver {
	const (
		regionMessage = "resolvers[].region must be a non-empty string"
		bucketMessage = "resolvers[].bucket must be an S3 bucket name"
	)

	resolver := Resolver{Type: ResolverS3}
	resolver.ID = readIdentifier(parse, fields.Get("id"), fields.At("id"), "resolvers[].id")
	fields.Get("type")
	endpoint := parse.String(fields.Get("endpoint"), fields.At("endpoint"), "resolvers[].endpoint must be a string")

	resolver.Region = parse.String(fields.Get("region"), fields.At("region"), regionMessage)
	parse.MinLength(resolver.Region, fields.At("region"), 1, regionMessage)
	parse.MaxLength(resolver.Region, fields.At("region"), 64, regionMessage)

	resolver.Bucket = parse.String(fields.Get("bucket"), fields.At("bucket"), bucketMessage)
	if !parse.Failed() && !IsBucketName(resolver.Bucket) {
		parse.Custom(fields.At("bucket"), bucketMessage)
	}

	resolver.PathStyle = parse.Bool(fields.Get("pathStyle"), fields.At("pathStyle"), "resolvers[].pathStyle must be a boolean")
	resolver.KeyTemplate = parse.String(fields.Get("keyTemplate"), fields.At("keyTemplate"), "resolvers[].keyTemplate must be a string")
	fields.Strict()
	if parse.Failed() {
		return Resolver{}
	}

	origin, ok := ParseHTTPSOrigin(endpoint)
	if !ok {
		parse.Custom(path, "resolvers[].endpoint must be an HTTPS origin without a path")

		return Resolver{}
	}
	resolver.Endpoint = origin

	if !resolver.PathStyle && strings.Contains(resolver.Bucket, ".") {
		parse.Custom(path, "resolvers[].pathStyle must be true for a bucket name with dots; virtual-hosted TLS cannot address it")

		return Resolver{}
	}

	if _, err := ParseKeyTemplate(resolver.KeyTemplate); err != nil {
		message := "resolvers[].keyTemplate is not a valid template"
		var violation *TemplateError
		if errors.As(err, &violation) {
			message = "resolvers[].keyTemplate: " + violation.Message
		}
		parse.Custom(path, message)

		return Resolver{}
	}

	return resolver
}

// ReadResolver reads one Source Resolver at path inside a larger document.
func ReadResolver(parse *schema.Parse, value schema.Value, path schema.Path) Resolver {
	const unknownFields = "resolvers[] contains missing or unknown fields"

	kind := parse.Discriminator(
		value, path, "type",
		[]string{string(ResolverUploadThing), string(ResolverTemplate), string(ResolverS3)},
		"resolvers[].type is not supported",
	)
	if parse.Failed() {
		return Resolver{}
	}

	fields := parse.Object(value, path, unknownFields)
	switch ResolverType(kind) {
	case ResolverTemplate:
		return readTemplateResolver(parse, fields, path)
	case ResolverS3:
		return readS3Resolver(parse, fields, path)
	default:
		return readUploadThingResolver(parse, fields)
	}
}

func readQualities(parse *schema.Parse, value schema.Value, path schema.Path) []int {
	const (
		empty   = "qualities must not be empty"
		invalid = "qualities[] must be an integer from 1 to 100"
	)

	items := parse.Array(value, path, empty)
	qualities := make([]int, 0, len(items))
	for index, item := range items {
		quality := parse.Int(item, path.At(index), invalid)
		parse.AtLeast(quality, path.At(index), 1, invalid)
		parse.AtMost(quality, path.At(index), 100, invalid)
		qualities = append(qualities, int(quality))
	}
	parse.MinItems(len(items), path, 1, empty)
	if parse.Failed() {
		return nil
	}

	identities := make([]string, len(qualities))
	for index, quality := range qualities {
		identities[index] = strconv.Itoa(quality)
	}
	if !unique(identities) {
		parse.Custom(path, "qualities must be unique")

		return nil
	}

	return qualities
}

// ReadSpacePolicy reads a Space policy at path inside a larger document, for
// wire schemas that carry policies.
func ReadSpacePolicy(parse *schema.Parse, value schema.Value, path schema.Path) SpacePolicy {
	const defaultQualityMessage = "defaultQuality must be one of the permitted qualities"

	fields := parse.Object(value, path, "Space policy contains missing or unknown fields")

	policy := SpacePolicy{}
	policy.ID = readIdentifier(parse, fields.Get("id"), fields.At("id"), "id")
	routeClass := parse.String(fields.Get("routeClass"), fields.At("routeClass"), "routeClass must be public or private")
	policy.Qualities = readQualities(parse, fields.Get("qualities"), fields.At("qualities"))
	defaultQuality := parse.Int(fields.Get("defaultQuality"), fields.At("defaultQuality"), defaultQualityMessage)
	policy.AllowedSourceOrigins = ReadSourceOriginRules(parse, fields.Get("allowedSourceOrigins"), fields.At("allowedSourceOrigins"))

	resolversPath := fields.At("resolvers")
	items := parse.Array(fields.Get("resolvers"), resolversPath, "resolvers must be an array")
	policy.Resolvers = make([]Resolver, 0, len(items))
	for index, item := range items {
		policy.Resolvers = append(policy.Resolvers, ReadResolver(parse, item, resolversPath.At(index)))
	}
	fields.Strict()
	if parse.Failed() {
		return SpacePolicy{}
	}

	permitted := false
	for _, quality := range policy.Qualities {
		if int64(quality) == defaultQuality {
			permitted = true
		}
	}
	if !permitted {
		parse.Custom(path, defaultQualityMessage)

		return SpacePolicy{}
	}
	policy.DefaultQuality = int(defaultQuality)

	resolverIDs := make([]string, len(policy.Resolvers))
	for index, resolver := range policy.Resolvers {
		resolverIDs[index] = resolver.ID
	}
	if !unique(resolverIDs) {
		parse.Custom(path, "resolver IDs must be unique inside a Space")

		return SpacePolicy{}
	}

	for _, resolver := range policy.Resolvers {
		// The retired uploadthing kind predates the allowlist rule; migration
		// 0003 adds the matching origins when it rewrites those rows into templates.
		if resolver.Type == ResolverUploadThing {
			continue
		}
		if ValidateResolverOrigins(resolver, policy.AllowedSourceOrigins) != nil {
			parse.Custom(path, "resolver "+resolver.ID+" can produce a location outside allowedSourceOrigins")

			return SpacePolicy{}
		}
	}

	switch RouteClass(routeClass) {
	case RoutePrivate, RoutePublic:
		policy.RouteClass = RouteClass(routeClass)
	default:
		parse.Custom(path, "routeClass must be public or private")

		return SpacePolicy{}
	}

	return policy
}

func policyError(parse *schema.Parse) error {
	if issue := parse.Issue(); issue != nil {
		return &PolicyError{Message: issue.Message}
	}

	return nil
}

// ParseSpacePolicy validates a policy document, such as an operator's form or
// a database row set, and returns it in canonical form. The error is a
// *PolicyError carrying the first violation.
func ParseSpacePolicy(value schema.Value) (SpacePolicy, error) {
	parse := &schema.Parse{}
	policy := ReadSpacePolicy(parse, value, nil)

	return policy, policyError(parse)
}

// ParseSourceOriginRules validates a Source Origin allowlist.
func ParseSourceOriginRules(value schema.Value) ([]SourceOriginRule, error) {
	parse := &schema.Parse{}
	rules := ReadSourceOriginRules(parse, value, nil)

	return rules, policyError(parse)
}

// ParseResolver validates one Source Resolver.
func ParseResolver(value schema.Value) (Resolver, error) {
	parse := &schema.Parse{}
	resolver := ReadResolver(parse, value, nil)

	return resolver, policyError(parse)
}

// Document is the policy as the JSON document ParseSpacePolicy reads.
func (policy SpacePolicy) Document() (schema.Value, error) {
	encoded, err := json.Marshal(policy)
	if err != nil {
		return schema.Value{}, err
	}

	return schema.Decode(encoded)
}

// Revalidate runs a policy built in memory through ParseSpacePolicy, so a
// caller that assembled or edited one stores only what the schema accepts.
func (policy SpacePolicy) Revalidate() (SpacePolicy, error) {
	document, err := policy.Document()
	if err != nil {
		return SpacePolicy{}, err
	}

	return ParseSpacePolicy(document)
}

// Document is the resolver as the JSON document ParseResolver reads.
func (resolver Resolver) Document() (schema.Value, error) {
	encoded, err := json.Marshal(resolver)
	if err != nil {
		return schema.Value{}, err
	}

	return schema.Decode(encoded)
}
