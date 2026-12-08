package protocol

import (
	"bytes"
	"regexp"
	"strconv"
	"time"

	"shutter/internal/clock"
	"shutter/internal/schema"
)

// EdgeServingGenerationHeader is the request header on an Edge snapshot read
// that names the generation the reading isolate already serves. It lets Control
// record a refresh without a separate report request.
const EdgeServingGenerationHeader = "x-shutter-edge-generation"

// EdgeRefreshReportHeader is the response header on a snapshot that tells the
// Edge whether Control still wants a refresh report for it.
const EdgeRefreshReportHeader = "x-shutter-edge-report"

// The values of EdgeRefreshReportHeader.
const (
	EdgeReportWanted  = "wanted"
	EdgeReportCurrent = "current"
)

// EdgeConfigError is the first thing wrong with an Edge configuration document.
type EdgeConfigError struct{ Message string }

func (err *EdgeConfigError) Error() string { return err.Message }

// EdgeCapabilityKey is one accepted Capability Key of a Space, as the Edge snapshot carries it.
type EdgeCapabilityKey struct {
	KeyID string
	Key   []byte
}

// EdgeConfigSnapshot is everything the Edge needs to serve: every active
// Space's policy and its accepted Capability Keys, at one registry generation.
type EdgeConfigSnapshot struct {
	Generation int64
	Spaces     []SpacePolicy
	// CapabilityKeys holds each Space's keys by Space ID, in the order the
	// registry lists them. A Space without an entry has no keys.
	CapabilityKeys map[string][]EdgeCapabilityKey
}

// orderedMembers writes string-keyed members in the order JSON.stringify gives
// an object those keys were assigned to: array-index keys ascending, then the
// rest in assignment order. A repeated key keeps its first position and its
// last value.
func orderedMembers(keys []string, value func(key string) ([]byte, error)) ([]byte, error) {
	seen := make(map[string]struct{}, len(keys))
	distinct := make([]string, 0, len(keys))
	for _, key := range keys {
		if _, repeated := seen[key]; !repeated {
			seen[key] = struct{}{}
			distinct = append(distinct, key)
		}
	}

	var out bytes.Buffer
	out.WriteByte('{')
	for index, key := range schema.PropertyOrder(distinct) {
		if index > 0 {
			out.WriteByte(',')
		}
		encodedKey, err := MarshalJS(key)
		if err != nil {
			return nil, err
		}
		encodedValue, err := value(key)
		if err != nil {
			return nil, err
		}
		out.Write(encodedKey)
		out.WriteByte(':')
		out.Write(encodedValue)
	}
	out.WriteByte('}')

	return out.Bytes(), nil
}

type rawJSON []byte

func (raw rawJSON) MarshalJSON() ([]byte, error) { return raw, nil }

func edgeCapabilityKeys(snapshot EdgeConfigSnapshot) ([]byte, error) {
	spaceIDs := make([]string, len(snapshot.Spaces))
	for index, space := range snapshot.Spaces {
		spaceIDs[index] = space.ID
	}

	return orderedMembers(spaceIDs, func(spaceID string) ([]byte, error) {
		keys := snapshot.CapabilityKeys[spaceID]
		keyIDs := make([]string, len(keys))
		encoded := make(map[string]string, len(keys))
		for index, key := range keys {
			material, err := EncodeCapabilityKey(key.Key)
			if err != nil {
				return nil, err
			}
			keyIDs[index] = key.KeyID
			encoded[key.KeyID] = material
		}

		return orderedMembers(keyIDs, func(keyID string) ([]byte, error) {
			return MarshalJS(encoded[keyID])
		})
	})
}

// SerializeEdgeConfigSnapshot writes the snapshot document the Edge reads.
func SerializeEdgeConfigSnapshot(snapshot EdgeConfigSnapshot, generatedAt time.Time) ([]byte, error) {
	capabilityKeys, err := edgeCapabilityKeys(snapshot)
	if err != nil {
		return nil, err
	}

	spaces := snapshot.Spaces
	if spaces == nil {
		spaces = []SpacePolicy{}
	}

	return MarshalJS(struct {
		SchemaVersion  string        `json:"schemaVersion"`
		Generation     int64         `json:"generation"`
		GeneratedAt    string        `json:"generatedAt"`
		Spaces         []SpacePolicy `json:"spaces"`
		CapabilityKeys rawJSON       `json:"capabilityKeys"`
	}{Version, snapshot.Generation, clock.ISO(generatedAt), spaces, capabilityKeys})
}

// ParseEdgeConfigRefreshReport reads the body of an Edge refresh report and
// returns the generation the Edge now serves. The error is an *EdgeConfigError.
func ParseEdgeConfigRefreshReport(value schema.Value) (int64, error) {
	const invalid = "generation must be a non-negative safe integer"

	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "Edge configuration refresh report contains missing or unknown fields")
	generation := parse.Int(fields.Get("generation"), fields.At("generation"), invalid)
	parse.AtLeast(generation, fields.At("generation"), 0, invalid)
	fields.Strict()

	if issue := parse.Issue(); issue != nil {
		return 0, &EdgeConfigError{Message: issue.Message}
	}

	return generation, nil
}

var generationHeaderPattern = regexp.MustCompile(`^(?:0|[1-9]\d{0,15})$`)

// ParseEdgeServingGeneration reads the serving-generation header value. It
// reports false for an absent or malformed one.
func ParseEdgeServingGeneration(value string) (int64, bool) {
	if !generationHeaderPattern.MatchString(value) {
		return 0, false
	}

	generation, err := strconv.ParseInt(value, 10, 64)
	if err != nil || generation > schema.MaxSafeInteger {
		return 0, false
	}

	return generation, true
}
