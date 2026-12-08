package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"time"

	"shutter/internal/protocol"
	"shutter/internal/schema"
)

// A policy spans three tables. Each read aggregates the child rows into JSON
// beside the Space row, so the whole policy comes back from one statement,
// which sees one snapshot without an enclosing transaction and costs one round
// trip. The aggregates order by row ID, the order the rows were written in.
// Every fragment below reads the Space through the alias `s`. The statements
// are the Node Control's, so both implementations ask Postgres the same thing.
const (
	originsJSON = `(select coalesce(json_agg(json_build_object(
      'origin', o.origin, 'path_prefix', o.path_prefix) order by o.id), '[]')
    from space_source_origins o where o.space_id = s.id)`

	resolversJSON = `(select coalesce(json_agg(json_build_object(
      'resolver_id', r.resolver_id, 'resolver_type', r.resolver_type, 'config', r.config)
      order by r.id), '[]')
    from space_resolvers r where r.space_id = s.id)`

	sealedCapabilityKeysJSON = `(select coalesce(json_agg(json_build_object(
      'key_id', k.key_id, 'sealed_nonce', k.sealed_nonce, 'sealed_key', k.sealed_key)
      order by k.id), '[]')
    from space_capability_keys k where k.space_id = s.id and k.disabled_at is null)`

	// spaceRecordColumns are the columns of one stored Space record, children included.
	spaceRecordColumns = `s.id, s.space_id, s.route_class, s.status, s.qualities,
  s.default_quality, s.created_at, s.updated_at, s.decommissioned_at,
  ` + originsJSON + ` as origins, ` + resolversJSON + ` as resolvers`

	// sealedCapabilityKeysColumn is the Space's accepted Capability Keys, still sealed, oldest first.
	sealedCapabilityKeysColumn = sealedCapabilityKeysJSON + ` as capability_keys`

	// spacePolicyWithKeysJSON is one Space as a JSON object, for a read that
	// returns every active Space in a single row.
	spacePolicyWithKeysJSON = `json_build_object('space_id', s.space_id,
  'route_class', s.route_class, 'qualities', s.qualities, 'default_quality', s.default_quality,
  'origins', ` + originsJSON + `, 'resolvers', ` + resolversJSON + `,
  'capability_keys', ` + sealedCapabilityKeysJSON + `)`

	// sealedResolverCredentialJSON is one sealed resolver credential as a JSON
	// object, for a `space_resolvers c` row.
	sealedResolverCredentialJSON = `json_build_object('access_key_id', c.credential_access_key_id,
  'nonce', c.sealed_credential_nonce, 'ciphertext', c.sealed_credential)`

	resolverCredentialColumns = `resolver_id, credential_access_key_id, sealed_credential_nonce, sealed_credential, credential_updated_at`
	apiTokenColumns           = `id, label, display_prefix, created_at, last_used_at, revoked_at`
	capabilityKeyColumns      = `id, key_id, accepted_at, disabled_at`
)

// errRowShape reports a row or JSON aggregate that is not what the statements
// above produce. It names no value.
var errRowShape = errors.New("a Space Registry row has an unexpected shape")

func textOf(value schema.Value) (string, error) {
	if value.Kind != schema.String {
		return "", errRowShape
	}

	return value.Text, nil
}

func integerOf(value schema.Value) (int64, error) {
	if value.Kind != schema.Number || value.Number != math.Trunc(value.Number) || math.Abs(value.Number) > schema.MaxSafeInteger {
		return 0, errRowShape
	}

	return int64(value.Number), nil
}

func itemsOf(value schema.Value) ([]schema.Value, error) {
	if value.Kind != schema.Array {
		return nil, errRowShape
	}

	return value.Items, nil
}

// jsonTimestamp reads a timestamp inside a JSON aggregate, which Postgres
// renders as ISO 8601 with an offset.
func jsonTimestamp(value schema.Value) (time.Time, error) {
	text, err := textOf(value)
	if err != nil {
		return time.Time{}, err
	}

	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, errRowShape
	}

	return parsed.UTC(), nil
}

func optionalJSONTimestamp(value schema.Value) (*time.Time, error) {
	if value.Kind == schema.Null {
		return nil, nil
	}

	parsed, err := jsonTimestamp(value)
	if err != nil {
		return nil, err
	}

	return &parsed, nil
}

func utc(instant *time.Time) *time.Time {
	if instant == nil {
		return nil
	}

	converted := instant.UTC()

	return &converted
}

// policyFromRow builds a policy from the columns one is stored in, whether
// they arrived as row columns or inside a JSON object, and runs it through
// the protocol's parser, which is the boundary that validates a stored policy.
func policyFromRow(row schema.Value) (protocol.SpacePolicy, error) {
	spaceID, err := textOf(row.Field("space_id"))
	if err != nil {
		return protocol.SpacePolicy{}, err
	}
	routeClass, err := textOf(row.Field("route_class"))
	if err != nil {
		return protocol.SpacePolicy{}, err
	}
	qualities, err := itemsOf(row.Field("qualities"))
	if err != nil {
		return protocol.SpacePolicy{}, err
	}
	for _, quality := range qualities {
		if _, err := integerOf(quality); err != nil {
			return protocol.SpacePolicy{}, err
		}
	}
	if _, err := integerOf(row.Field("default_quality")); err != nil {
		return protocol.SpacePolicy{}, err
	}

	originRows, err := itemsOf(row.Field("origins"))
	if err != nil {
		return protocol.SpacePolicy{}, err
	}
	origins := make([]schema.Value, 0, len(originRows))
	for _, originRow := range originRows {
		origin, err := textOf(originRow.Field("origin"))
		if err != nil {
			return protocol.SpacePolicy{}, err
		}
		pathPrefix, err := textOf(originRow.Field("path_prefix"))
		if err != nil {
			return protocol.SpacePolicy{}, err
		}
		// The parser canonicalizes the root prefix "/" by omitting it.
		origins = append(origins, schema.ObjectOf(
			schema.Pair{Key: "origin", Value: schema.StringOf(origin)},
			schema.Pair{Key: "pathPrefix", Value: schema.StringOf(pathPrefix)},
		))
	}

	resolverRows, err := itemsOf(row.Field("resolvers"))
	if err != nil {
		return protocol.SpacePolicy{}, err
	}
	resolvers := make([]schema.Value, 0, len(resolverRows))
	for _, resolverRow := range resolverRows {
		resolverID, err := textOf(resolverRow.Field("resolver_id"))
		if err != nil {
			return protocol.SpacePolicy{}, err
		}
		resolverType, err := textOf(resolverRow.Field("resolver_type"))
		if err != nil {
			return protocol.SpacePolicy{}, err
		}
		config := resolverRow.Field("config")
		if config.Kind != schema.Object {
			return protocol.SpacePolicy{}, errRowShape
		}

		// The kind-specific public fields, with the row's own identifier and
		// type laid over them.
		pairs := make([]schema.Pair, 0, len(config.Keys)+2)
		for _, key := range config.Keys {
			pairs = append(pairs, schema.Pair{Key: key, Value: config.Field(key)})
		}
		pairs = append(pairs,
			schema.Pair{Key: "id", Value: schema.StringOf(resolverID)},
			schema.Pair{Key: "type", Value: schema.StringOf(resolverType)},
		)
		resolvers = append(resolvers, schema.ObjectOf(pairs...))
	}

	return protocol.ParseSpacePolicy(schema.ObjectOf(
		schema.Pair{Key: "id", Value: schema.StringOf(spaceID)},
		schema.Pair{Key: "routeClass", Value: schema.StringOf(routeClass)},
		schema.Pair{Key: "qualities", Value: row.Field("qualities")},
		schema.Pair{Key: "defaultQuality", Value: row.Field("default_quality")},
		schema.Pair{Key: "allowedSourceOrigins", Value: schema.ArrayOf(origins...)},
		schema.Pair{Key: "resolvers", Value: schema.ArrayOf(resolvers...)},
	))
}

// spaceRow is one row of spaceRecordColumns.
type spaceRow struct {
	recordID         int64
	spaceID          string
	routeClass       string
	status           string
	qualities        []int32
	defaultQuality   int32
	createdAt        time.Time
	updatedAt        time.Time
	decommissionedAt *time.Time
	origins          []byte
	resolvers        []byte
}

// targets lists the scan destinations for spaceRecordColumns, in column order.
func (row *spaceRow) targets() []any {
	return []any{
		&row.recordID, &row.spaceID, &row.routeClass, &row.status, &row.qualities,
		&row.defaultQuality, &row.createdAt, &row.updatedAt, &row.decommissionedAt,
		&row.origins, &row.resolvers,
	}
}

func (row *spaceRow) policy() (protocol.SpacePolicy, error) {
	origins, err := schema.Decode(row.origins)
	if err != nil {
		return protocol.SpacePolicy{}, errRowShape
	}
	resolvers, err := schema.Decode(row.resolvers)
	if err != nil {
		return protocol.SpacePolicy{}, errRowShape
	}

	qualities := make([]schema.Value, len(row.qualities))
	for index, quality := range row.qualities {
		qualities[index] = schema.NumberOf(float64(quality))
	}

	return policyFromRow(schema.ObjectOf(
		schema.Pair{Key: "space_id", Value: schema.StringOf(row.spaceID)},
		schema.Pair{Key: "route_class", Value: schema.StringOf(row.routeClass)},
		schema.Pair{Key: "qualities", Value: schema.ArrayOf(qualities...)},
		schema.Pair{Key: "default_quality", Value: schema.NumberOf(float64(row.defaultQuality))},
		schema.Pair{Key: "origins", Value: origins},
		schema.Pair{Key: "resolvers", Value: resolvers},
	))
}

func (row *spaceRow) record() (SpaceRecord, error) {
	policy, err := row.policy()
	if err != nil {
		return SpaceRecord{}, err
	}

	status := Status(row.status)
	if status != StatusActive && status != StatusDecommissioned {
		return SpaceRecord{}, errRowShape
	}

	return SpaceRecord{
		Policy:           policy,
		Status:           status,
		CreatedAt:        row.createdAt.UTC(),
		UpdatedAt:        row.updatedAt.UTC(),
		DecommissionedAt: utc(row.decommissionedAt),
	}, nil
}

// sealedKeyRow is one accepted Capability Key as it is stored.
type sealedKeyRow struct {
	keyID  string
	sealed Sealed
}

func sealedKeyRows(value schema.Value) ([]sealedKeyRow, error) {
	items, err := itemsOf(value)
	if err != nil {
		return nil, err
	}

	rows := make([]sealedKeyRow, 0, len(items))
	for _, item := range items {
		keyID, err := textOf(item.Field("key_id"))
		if err != nil {
			return nil, err
		}
		nonce, err := textOf(item.Field("sealed_nonce"))
		if err != nil {
			return nil, err
		}
		ciphertext, err := textOf(item.Field("sealed_key"))
		if err != nil {
			return nil, err
		}
		rows = append(rows, sealedKeyRow{keyID: keyID, sealed: Sealed{Nonce: nonce, Ciphertext: ciphertext}})
	}

	return rows, nil
}

func decodeSealedKeyRows(encoded []byte) ([]sealedKeyRow, error) {
	value, err := schema.Decode(encoded)
	if err != nil {
		return nil, errRowShape
	}

	return sealedKeyRows(value)
}

// sealedCredential is one sealed resolver credential as a read returns it.
type sealedCredential struct {
	accessKeyID string
	sealed      Sealed
}

// decodeSealedCredential reads sealedResolverCredentialJSON. A nil document is
// a resolver without a credential.
func decodeSealedCredential(encoded []byte) (*sealedCredential, error) {
	if encoded == nil {
		return nil, nil
	}

	value, err := schema.Decode(encoded)
	if err != nil {
		return nil, errRowShape
	}
	if value.Kind == schema.Null {
		return nil, nil
	}

	accessKeyID, err := textOf(value.Field("access_key_id"))
	if err != nil {
		return nil, err
	}
	nonce, err := textOf(value.Field("nonce"))
	if err != nil {
		return nil, err
	}
	ciphertext, err := textOf(value.Field("ciphertext"))
	if err != nil {
		return nil, err
	}

	return &sealedCredential{accessKeyID: accessKeyID, sealed: Sealed{Nonce: nonce, Ciphertext: ciphertext}}, nil
}

// resolverConfig is the kind-specific public fields of a resolver, as the
// `config` column stores them.
func resolverConfig(resolver protocol.Resolver) (string, error) {
	var config any
	switch resolver.Type {
	case protocol.ResolverTemplate:
		var placeholders bytes.Buffer
		placeholders.WriteByte('{')
		for index, placeholder := range resolver.Placeholders {
			if index > 0 {
				placeholders.WriteByte(',')
			}
			name, err := json.Marshal(placeholder.Name)
			if err != nil {
				return "", err
			}
			policy, err := json.Marshal(struct {
				Allowed []string `json:"allowed,omitempty"`
			}{placeholder.Allowed})
			if err != nil {
				return "", err
			}
			placeholders.Write(name)
			placeholders.WriteByte(':')
			placeholders.Write(policy)
		}
		placeholders.WriteByte('}')

		config = struct {
			URL          string          `json:"url"`
			Placeholders json.RawMessage `json:"placeholders"`
		}{resolver.URL, placeholders.Bytes()}
	case protocol.ResolverS3:
		config = struct {
			Endpoint    string `json:"endpoint"`
			Region      string `json:"region"`
			Bucket      string `json:"bucket"`
			PathStyle   bool   `json:"pathStyle"`
			KeyTemplate string `json:"keyTemplate"`
		}{resolver.Endpoint, resolver.Region, resolver.Bucket, resolver.PathStyle, resolver.KeyTemplate}
	default:
		return "", invalid("the uploadthing resolver kind can no longer be stored")
	}

	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	// Postgres stores the text, not the escapes, so `&` and `<` go in as written.
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(config); err != nil {
		return "", err
	}

	return string(bytes.TrimRight(encoded.Bytes(), "\n")), nil
}
