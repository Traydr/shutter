package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"

	"shutter/internal/protocol"
	"shutter/internal/schema"
)

// ImportToken is one API token of an import: its label and the token itself.
type ImportToken struct {
	Label string
	Token string
}

// ImportSpace is one Space of an import with the credentials it starts with.
type ImportSpace struct {
	Policy         protocol.SpacePolicy
	APITokens      []ImportToken
	CapabilityKeys CapabilityKeys
}

// Import is a one-shot Space Registry import document, schema version v1.
type Import struct {
	Spaces []ImportSpace
}

// ImportResult says what an import wrote.
type ImportResult struct {
	Generation int64
	SpaceCount int
}

// ImportError is the first thing wrong with an import document. Its message
// names a field, never token or key material.
type ImportError struct{ Message string }

func (err *ImportError) Error() string { return err.Message }

// The messages of the import document's strict objects.
const (
	importFields        = "registry import has unexpected fields"
	importSpaceFields   = "spaces[] has unexpected fields"
	importKeyFields     = "capabilityKeys[] has unexpected fields"
	importNotV1         = "registry import is not v1"
	policyFields        = "Space policy contains missing or unknown fields"
	originRuleFields    = "allowedSourceOrigins[] contains missing or unknown fields"
	resolverFields      = "resolvers[] contains missing or unknown fields"
	placeholderFields   = "resolvers[].placeholders[] contains unknown fields"
	importKeyInvalid    = "capabilityKeys[] is invalid"
	importSpaceIDUnique = "registry import Space IDs must be unique"
)

// unknownKeys is the issue a strict object raises for keys outside known: the
// object's own message, or the validator's default when it has none.
func unknownKeys(value schema.Value, message string, known ...string) (string, bool) {
	unknown := []string{}
	for _, key := range value.Keys {
		declared := false
		for _, name := range known {
			declared = declared || name == key
		}
		if !declared {
			unknown = append(unknown, strconv.Quote(key))
		}
	}
	if len(unknown) == 0 {
		return "", false
	}
	if message != "" {
		return message, true
	}

	label := "Unrecognized key: "
	if len(unknown) > 1 {
		label = "Unrecognized keys: "
	}

	return label + strings.Join(unknown, ", "), true
}

// firstOf returns the first issue the items raise, in order.
func firstOf(items []schema.Value, issue func(schema.Value) (string, bool)) (string, bool) {
	for _, item := range items {
		if message, found := issue(item); found {
			return message, true
		}
	}

	return "", false
}

func itemsIn(value schema.Value) []schema.Value {
	if value.Kind != schema.Array {
		return nil
	}

	return value.Items
}

func resolverUnknownField(resolver schema.Value) (string, bool) {
	if resolver.Kind != schema.Object {
		return "", false
	}

	kind := resolver.Field("type")
	if kind.Kind != schema.String {
		return "", false
	}
	switch protocol.ResolverType(kind.Text) {
	case protocol.ResolverUploadThing:
		return unknownKeys(resolver, resolverFields, "id", "type", "allowedProjectIds")
	case protocol.ResolverS3:
		return unknownKeys(resolver, resolverFields, "id", "type", "endpoint", "region", "bucket", "pathStyle", "keyTemplate")
	case protocol.ResolverTemplate:
		if placeholders := resolver.Field("placeholders"); placeholders.Kind == schema.Object {
			for _, name := range placeholders.Keys {
				placeholder := placeholders.Field(name)
				if placeholder.Kind != schema.Object {
					continue
				}
				if message, found := unknownKeys(placeholder, placeholderFields, "allowed"); found {
					return message, true
				}
			}
		}

		return unknownKeys(resolver, resolverFields, "id", "type", "url", "placeholders")
	default:
		return "", false
	}
}

func policyUnknownField(policy schema.Value) (string, bool) {
	if policy.Kind != schema.Object {
		return "", false
	}

	if message, found := firstOf(itemsIn(policy.Field("allowedSourceOrigins")), func(rule schema.Value) (string, bool) {
		if rule.Kind != schema.Object {
			return "", false
		}

		return unknownKeys(rule, originRuleFields, "origin", "pathPrefix")
	}); found {
		return message, true
	}
	if message, found := firstOf(itemsIn(policy.Field("resolvers")), resolverUnknownField); found {
		return message, true
	}

	return unknownKeys(policy, policyFields, "id", "routeClass", "qualities", "defaultQuality", "allowedSourceOrigins", "resolvers")
}

func spaceUnknownField(space schema.Value) (string, bool) {
	if space.Kind != schema.Object {
		return "", false
	}

	if message, found := policyUnknownField(space.Field("policy")); found {
		return message, true
	}
	if message, found := firstOf(itemsIn(space.Field("apiTokens")), func(token schema.Value) (string, bool) {
		if token.Kind != schema.Object {
			return "", false
		}

		return unknownKeys(token, "", "label", "token")
	}); found {
		return message, true
	}
	if message, found := firstOf(itemsIn(space.Field("capabilityKeys")), func(key schema.Value) (string, bool) {
		if key.Kind != schema.Object {
			return "", false
		}

		return unknownKeys(key, importKeyFields, "keyId", "key")
	}); found {
		return message, true
	}

	return unknownKeys(space, importSpaceFields, "policy", "apiTokens", "capabilityKeys")
}

// firstUnknownField finds the first unknown field anywhere in an import
// document, in the order the document is validated: an object's fields before
// its own unknown keys.
func firstUnknownField(document schema.Value) (string, bool) {
	if document.Kind != schema.Object {
		return "", false
	}
	if message, found := firstOf(itemsIn(document.Field("spaces")), spaceUnknownField); found {
		return message, true
	}

	return unknownKeys(document, importFields, "schemaVersion", "spaces")
}

func readImportSpace(parse *schema.Parse, value schema.Value, path schema.Path) ImportSpace {
	fields := parse.Object(value, path, importSpaceFields)
	space := ImportSpace{}
	space.Policy = protocol.ReadSpacePolicy(parse, fields.Get("policy"), fields.At("policy"))

	tokensPath := fields.At("apiTokens")
	tokens := parse.Array(fields.Get("apiTokens"), tokensPath, "")
	space.APITokens = make([]ImportToken, 0, len(tokens))
	for index, item := range tokens {
		token := parse.Object(item, tokensPath.At(index), "")
		space.APITokens = append(space.APITokens, ImportToken{
			Label: parse.String(token.Get("label"), token.At("label"), ""),
			Token: parse.String(token.Get("token"), token.At("token"), ""),
		})
		token.Strict()
	}

	keysPath := fields.At("capabilityKeys")
	keys := parse.Array(fields.Get("capabilityKeys"), keysPath, "")
	space.CapabilityKeys = make(CapabilityKeys, 0, len(keys))
	for index, item := range keys {
		key := parse.Object(item, keysPath.At(index), importKeyFields)
		keyID := parse.String(key.Get("keyId"), key.At("keyId"), "")
		encoded := parse.String(key.Get("key"), key.At("key"), "")
		if !parse.Failed() {
			decoded, err := protocol.DecodeCapabilityKey(encoded)
			if err != nil {
				parse.Custom(key.At("key"), importKeyInvalid)
			}
			space.CapabilityKeys = append(space.CapabilityKeys, CapabilityKey{KeyID: keyID, Key: decoded})
		}
		key.Strict()
	}
	fields.Strict()

	return space
}

// ParseImport validates an import document. The error is an *ImportError. An
// unknown field is reported ahead of any other defect, so an operator sees a
// possible secret in the wrong place before anything else.
func ParseImport(document schema.Value) (Import, error) {
	parse := &schema.Parse{}
	fields := parse.Object(document, nil, importFields)
	parse.Literal(fields.Get("schemaVersion"), fields.At("schemaVersion"), "v1", importNotV1)

	spacesPath := fields.At("spaces")
	items := parse.Array(fields.Get("spaces"), spacesPath, "")
	parsed := Import{Spaces: make([]ImportSpace, 0, len(items))}
	for index, item := range items {
		parsed.Spaces = append(parsed.Spaces, readImportSpace(parse, item, spacesPath.At(index)))
	}
	parse.MinItems(len(items), spacesPath, 1, importNotV1)
	fields.Strict()

	if message, found := firstUnknownField(document); found {
		return Import{}, &ImportError{Message: message}
	}
	if issue := parse.Issue(); issue != nil {
		return Import{}, &ImportError{Message: issue.Message}
	}

	seen := map[string]struct{}{}
	for _, space := range parsed.Spaces {
		if _, repeated := seen[space.Policy.ID]; repeated {
			return Import{}, &ImportError{Message: importSpaceIDUnique}
		}
		seen[space.Policy.ID] = struct{}{}
	}

	return parsed, nil
}

// Verification failures of an import. Each rolls the whole import back.
var (
	errImportedPolicies = errors.New("the imported Space policies did not verify")
	errImportedKeys     = errors.New("the imported Capability Keys did not verify")
	errImportedToken    = errors.New("an imported API token did not verify")
)

// ImportRegistry writes every Space of an import with its tokens and keys in
// one transaction, then reads them back through the registry before it
// commits. Any failure leaves the registry as it was.
func ImportRegistry(ctx context.Context, registry Registry, input Import) (ImportResult, error) {
	result := ImportResult{SpaceCount: len(input.Spaces)}
	err := registry.WithTransaction(ctx, func(transaction Transaction) error {
		for _, space := range input.Spaces {
			created, err := transaction.CreateSpace(ctx, space.Policy, nil)
			if err != nil {
				return err
			}
			result.Generation = created.Generation

			for _, token := range space.APITokens {
				supplied := token.Token
				issued, err := transaction.IssueAPIToken(ctx, space.Policy.ID, token.Label, &supplied)
				if err != nil {
					return err
				}
				result.Generation = issued.Generation
			}
			for _, key := range space.CapabilityKeys {
				added, err := transaction.AddCapabilityKey(ctx, space.Policy.ID, key.KeyID, key.Key)
				if err != nil {
					return err
				}
				result.Generation = added.Generation
			}
		}

		snapshot, err := transaction.LoadEdgeSnapshot(ctx)
		if err != nil {
			return err
		}

		expected := make([]protocol.SpacePolicy, len(input.Spaces))
		for index, space := range input.Spaces {
			expected[index] = space.Policy
		}
		stored, err := json.Marshal(snapshot.Spaces)
		if err != nil {
			return err
		}
		supplied, err := json.Marshal(expected)
		if err != nil {
			return err
		}
		if len(snapshot.Spaces) != len(input.Spaces) || !bytes.Equal(stored, supplied) {
			return errImportedPolicies
		}

		for _, space := range input.Spaces {
			storedKeys := snapshot.CapabilityKeys[space.Policy.ID]
			if len(storedKeys) != len(space.CapabilityKeys) {
				return errImportedKeys
			}
			for _, key := range space.CapabilityKeys {
				storedKey, found := storedKeys.Lookup(key.KeyID)
				if !found || !bytes.Equal(storedKey, key.Key) {
					return errImportedKeys
				}
			}
			for _, token := range space.APITokens {
				verified, err := transaction.VerifyAPIToken(ctx, space.Policy.ID, token.Token)
				if err != nil {
					return err
				}
				if !verified {
					return errImportedToken
				}
			}
		}

		return nil
	})
	if err != nil {
		return ImportResult{}, err
	}

	return result, nil
}

// ImportDocument reads an import document, validates it, and imports it. It is
// what `control import-spaces` runs. A document that is not JSON is refused
// with schema.ErrSyntax and a document the schema refuses with an *ImportError,
// both before anything is written.
func ImportDocument(ctx context.Context, registry Registry, document io.Reader) (ImportResult, error) {
	encoded, err := io.ReadAll(document)
	if err != nil {
		return ImportResult{}, err
	}

	decoded, err := schema.Decode(encoded)
	if err != nil {
		return ImportResult{}, err
	}
	input, err := ParseImport(decoded)
	if err != nil {
		return ImportResult{}, err
	}

	return ImportRegistry(ctx, registry, input)
}
