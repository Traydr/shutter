// Package adminwire is the `/v1/admin` wire between Control and the admin
// application: the request bodies Control reads and the response bodies it
// writes. The TypeScript source of truth is packages/admin-api; the vectors in
// ../protocol/testdata/admin-wire.json are generated from it and pin this port.
//
// Every timestamp is an ISO instant string; every mutation answers with the
// registry generation it produced; a credential's secret travels once, in the
// body of the response that issued it, and never again.
package adminwire

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"shutter/internal/protocol"
	"shutter/internal/registry"
	"shutter/internal/schema"
)

// Error is the first thing wrong with a request body, in one line that names
// where the defect is without echoing submitted text.
type Error struct{ Message string }

func (err *Error) Error() string { return err.Message }

var (
	fieldName  = regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`)
	indexDigit = regexp.MustCompile(`^\d+$`)
)

// issueLocation says where an issue sits, as far as the path stays inside this
// contract's own field names and array indexes. A record key or an unknown key
// is submitted text, so the path stops before it and nothing submitted is echoed.
func issueLocation(path schema.Path) string {
	segments := []string{}
	for _, segment := range path {
		text := fmt.Sprint(segment)
		if !fieldName.MatchString(text) && !indexDigit.MatchString(text) {
			break
		}
		segments = append(segments, text)
	}
	if len(segments) == 0 {
		return "the document"
	}

	return strings.Join(segments, ".")
}

// wireError writes one line for the first issue. A custom issue carries a
// curated message from this contract or the protocol schemas; every other issue
// is reduced to its location and a description of the expected value, never the value.
func wireError(parse *schema.Parse) error {
	issue := parse.Issue()
	if issue == nil {
		return nil
	}

	location := issueLocation(issue.Path)
	switch issue.Code {
	case "custom":
		return &Error{Message: issue.Message}
	case "unrecognized_keys":
		return &Error{Message: location + " has an unknown field"}
	default:
		return &Error{Message: location + ": " + issue.Message}
	}
}

func readNonEmpty(parse *schema.Parse, value schema.Value, path schema.Path) string {
	text := parse.String(value, path, "")
	parse.MinLength(text, path, 1, "")

	return text
}

func readIntegers(parse *schema.Parse, value schema.Value, path schema.Path) []int64 {
	items := parse.Array(value, path, "")
	integers := make([]int64, 0, len(items))
	for index, item := range items {
		integers = append(integers, parse.Int(item, path.At(index), ""))
	}

	return integers
}

func numbers(integers []int64) schema.Value {
	items := make([]schema.Value, len(integers))
	for index, integer := range integers {
		items[index] = schema.NumberOf(float64(integer))
	}

	return schema.ArrayOf(items...)
}

// ParseCreateSpaceRequest reads a new Space: the policy fields an operator
// chooses. Resolvers are added afterwards through their own routes, so a create
// carries none. The error is an *Error.
func ParseCreateSpaceRequest(value schema.Value) (protocol.SpacePolicy, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")

	id := parse.String(fields.Get("id"), fields.At("id"), "")
	routeClass := parse.String(fields.Get("routeClass"), fields.At("routeClass"), "")
	qualities := readIntegers(parse, fields.Get("qualities"), fields.At("qualities"))
	defaultQuality := parse.Int(fields.Get("defaultQuality"), fields.At("defaultQuality"), "")

	originsPath := fields.At("allowedSourceOrigins")
	rawOrigins := parse.Array(fields.Get("allowedSourceOrigins"), originsPath, "")
	origins := make([]schema.Value, 0, len(rawOrigins))
	for index, raw := range rawOrigins {
		rule := parse.Object(raw, originsPath.At(index), "")
		pairs := []schema.Pair{{Key: "origin", Value: schema.StringOf(parse.String(rule.Get("origin"), rule.At("origin"), ""))}}
		if pathPrefix, present := parse.OptionalString(rule.Get("pathPrefix"), rule.At("pathPrefix"), ""); present {
			pairs = append(pairs, schema.Pair{Key: "pathPrefix", Value: schema.StringOf(pathPrefix)})
		}
		rule.Strict()
		origins = append(origins, schema.ObjectOf(pairs...))
	}
	fields.Strict()
	if err := wireError(parse); err != nil {
		return protocol.SpacePolicy{}, err
	}

	policy, err := protocol.ParseSpacePolicy(schema.ObjectOf(
		schema.Pair{Key: "id", Value: schema.StringOf(id)},
		schema.Pair{Key: "routeClass", Value: schema.StringOf(routeClass)},
		schema.Pair{Key: "qualities", Value: numbers(qualities)},
		schema.Pair{Key: "defaultQuality", Value: schema.NumberOf(float64(defaultQuality))},
		schema.Pair{Key: "allowedSourceOrigins", Value: schema.ArrayOf(origins...)},
		schema.Pair{Key: "resolvers", Value: schema.ArrayOf()},
	))
	if err != nil {
		var refused *protocol.PolicyError
		if errors.As(err, &refused) {
			return protocol.SpacePolicy{}, &Error{Message: refused.Message}
		}

		return protocol.SpacePolicy{}, &Error{Message: "Space policy is invalid"}
	}

	return policy, nil
}

// ParseUpdateSpacePolicyRequest reads the policy fields that may change after
// creation. The update's Resolvers stay nil: the registry keeps the stored list
// under its lock. Qualities are checked for shape only; the registry validates
// the edited policy as a whole.
func ParseUpdateSpacePolicyRequest(value schema.Value) (registry.PolicyUpdate, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")

	qualities := readIntegers(parse, fields.Get("qualities"), fields.At("qualities"))
	defaultQuality := parse.Int(fields.Get("defaultQuality"), fields.At("defaultQuality"), "")
	origins := protocol.ReadSourceOriginRules(parse, fields.Get("allowedSourceOrigins"), fields.At("allowedSourceOrigins"))
	fields.Strict()
	if err := wireError(parse); err != nil {
		return registry.PolicyUpdate{}, err
	}

	update := registry.PolicyUpdate{
		Qualities:            make([]int, len(qualities)),
		DefaultQuality:       int(defaultQuality),
		AllowedSourceOrigins: origins,
	}
	for index, quality := range qualities {
		update.Qualities[index] = int(quality)
	}

	return update, nil
}

// ResolverCredential is the credential an s3 resolver reads with, as an operator submits it.
type ResolverCredential struct {
	AccessKeyID     string
	SecretAccessKey string
}

// ResolverRequest is a resolver to store, as the protocol defines it, plus the
// credential an s3 resolver reads with. On a replace the credential is
// optional: nil keeps the stored pair. The resolver's ID must match the route
// it is sent to.
type ResolverRequest struct {
	Resolver   protocol.Resolver
	Credential *ResolverCredential
}

// ParseResolverRequest reads a resolver create or replace.
func ParseResolverRequest(value schema.Value) (ResolverRequest, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")

	request := ResolverRequest{}
	request.Resolver = protocol.ReadResolver(parse, fields.Get("resolver"), fields.At("resolver"))
	if raw := fields.Get("credential"); raw.Kind != schema.Undefined {
		credential := parse.Object(raw, fields.At("credential"), "")
		request.Credential = &ResolverCredential{
			AccessKeyID:     readNonEmpty(parse, credential.Get("accessKeyId"), credential.At("accessKeyId")),
			SecretAccessKey: readNonEmpty(parse, credential.Get("secretAccessKey"), credential.At("secretAccessKey")),
		}
		credential.Strict()
	}
	fields.Strict()
	if err := wireError(parse); err != nil {
		return ResolverRequest{}, err
	}

	return request, nil
}

// ParseTestResolverRequest reads the sample reference the Test panel resolves:
// one segment per placeholder.
func ParseTestResolverRequest(value schema.Value) ([]string, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")

	path := fields.At("reference")
	items := parse.Array(fields.Get("reference"), path, "")
	reference := make([]string, 0, len(items))
	for index, item := range items {
		reference = append(reference, readNonEmpty(parse, item, path.At(index)))
	}
	parse.MinItems(len(items), path, 1, "")
	fields.Strict()
	if err := wireError(parse); err != nil {
		return nil, err
	}

	return reference, nil
}

func parseBoundedName(value schema.Value, field string, maximum int) (string, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")
	name := readNonEmpty(parse, fields.Get(field), fields.At(field))
	parse.MaxLength(name, fields.At(field), maximum, "")
	fields.Strict()
	if err := wireError(parse); err != nil {
		return "", err
	}

	return name, nil
}

// ParseIssueAPITokenRequest reads a token issuance and returns the token's label.
func ParseIssueAPITokenRequest(value schema.Value) (string, error) {
	return parseBoundedName(value, "label", 128)
}

// ParseAddCapabilityKeyRequest reads a Capability Key addition and returns the key's identifier.
func ParseAddCapabilityKeyRequest(value schema.Value) (string, error) {
	return parseBoundedName(value, "keyId", 64)
}
