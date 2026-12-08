package adminwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"shutter/internal/protocol"
	"shutter/internal/registry"
	"shutter/internal/schema"
)

// wireFixtures is ../protocol/testdata/admin-wire.json, generated from
// packages/admin-api by apps/control/src/go-port.test.ts. Its expected values
// are TypeScript's answers.
type wireFixtures struct {
	Requests struct {
		CreateSpace       []requestVector `json:"createSpace"`
		UpdateSpacePolicy []requestVector `json:"updateSpacePolicy"`
		Resolver          []requestVector `json:"resolver"`
		TestResolver      []requestVector `json:"testResolver"`
		IssueAPIToken     []requestVector `json:"issueApiToken"`
		AddCapabilityKey  []requestVector `json:"addCapabilityKey"`
	} `json:"requests"`
	Responses struct {
		Overview              []responseVector `json:"overview"`
		SpaceDetail           []responseVector `json:"spaceDetail"`
		SpaceMutation         []responseVector `json:"spaceMutation"`
		ResolverTestResult    []responseVector `json:"resolverTestResult"`
		IssuedAPIToken        []responseVector `json:"issuedApiToken"`
		APITokenMutation      []responseVector `json:"apiTokenMutation"`
		IssuedCapabilityKey   []responseVector `json:"issuedCapabilityKey"`
		CapabilityKeyMutation []responseVector `json:"capabilityKeyMutation"`
	} `json:"responses"`
}

type requestVector struct {
	Name   string  `json:"name"`
	Input  string  `json:"input"`
	Output *string `json:"output"`
	Error  *string `json:"error"`
	Port   string  `json:"port"`
}

type responseVector struct {
	Name string `json:"name"`
	Body string `json:"body"`
}

func loadFixtures(t *testing.T) wireFixtures {
	t.Helper()
	data, err := os.ReadFile("../protocol/testdata/admin-wire.json")
	if err != nil {
		t.Fatal(err)
	}

	var fixtures wireFixtures
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fixtures); err != nil {
		t.Fatal(err)
	}
	if len(fixtures.Requests.CreateSpace) == 0 || len(fixtures.Responses.Overview) == 0 {
		t.Fatal("fixtures are empty")
	}

	return fixtures
}

func document(t *testing.T, text string) schema.Value {
	t.Helper()
	value, err := schema.Decode([]byte(text))
	if err != nil {
		t.Fatalf("fixture document %q is not JSON: %v", text, err)
	}

	return value
}

// checkRequests asserts a request parser reports TypeScript's problem detail,
// or produces a value that serializes to TypeScript's output.
func checkRequests(t *testing.T, kind string, vectors []requestVector, parse func(value schema.Value) (any, error)) {
	t.Helper()
	if len(vectors) == 0 {
		t.Fatalf("%s: no vectors", kind)
	}

	for _, vector := range vectors {
		output, err := parse(document(t, vector.Input))

		var refused *Error
		if err != nil && !errors.As(err, &refused) {
			t.Errorf("%s, %s: error %v is not an *Error", kind, vector.Name, err)

			continue
		}

		switch {
		case vector.Port == "stricter":
			if vector.Output == nil {
				t.Errorf("%s, %s: a stricter vector must be one TypeScript accepts", kind, vector.Name)
			}
			if err == nil {
				t.Errorf("%s, %s: accepted, but the Go port is expected to refuse it", kind, vector.Name)
			}
		case vector.Error != nil:
			if err == nil || refused.Message != *vector.Error {
				t.Errorf("%s, %s: error = %v, want %q", kind, vector.Name, err, *vector.Error)
			}
		case err != nil:
			t.Errorf("%s, %s: refused with %q, TypeScript accepts it", kind, vector.Name, refused.Message)
		default:
			encoded, err := protocol.MarshalJS(output)
			if err != nil {
				t.Fatal(err)
			}
			if string(encoded) != *vector.Output {
				t.Errorf("%s, %s:\n  got  %s\n  want %s", kind, vector.Name, encoded, *vector.Output)
			}
		}
	}
}

func TestRequestParsingMatchesTypeScript(t *testing.T) {
	requests := loadFixtures(t).Requests

	checkRequests(t, "create Space", requests.CreateSpace, func(value schema.Value) (any, error) {
		return ParseCreateSpaceRequest(value)
	})
	checkRequests(t, "update policy", requests.UpdateSpacePolicy, func(value schema.Value) (any, error) {
		update, err := ParseUpdateSpacePolicyRequest(value)
		if update.Resolvers != nil || update.ResolverCredentials != nil {
			t.Error("a policy update must leave the resolvers to the registry")
		}
		qualities := update.Qualities
		if qualities == nil {
			qualities = []int{}
		}

		return struct {
			Qualities            []int                       `json:"qualities"`
			DefaultQuality       int                         `json:"defaultQuality"`
			AllowedSourceOrigins []protocol.SourceOriginRule `json:"allowedSourceOrigins"`
		}{qualities, update.DefaultQuality, update.AllowedSourceOrigins}, err
	})
	checkRequests(t, "resolver", requests.Resolver, func(value schema.Value) (any, error) {
		request, err := ParseResolverRequest(value)

		type credential struct {
			AccessKeyID     string `json:"accessKeyId"`
			SecretAccessKey string `json:"secretAccessKey"`
		}
		var wire *credential
		if request.Credential != nil {
			wire = &credential{request.Credential.AccessKeyID, request.Credential.SecretAccessKey}
		}

		return struct {
			Resolver   protocol.Resolver `json:"resolver"`
			Credential *credential       `json:"credential,omitempty"`
		}{request.Resolver, wire}, err
	})
	checkRequests(t, "test resolver", requests.TestResolver, func(value schema.Value) (any, error) {
		reference, err := ParseTestResolverRequest(value)

		return map[string][]string{"reference": reference}, err
	})
	checkRequests(t, "issue API token", requests.IssueAPIToken, func(value schema.Value) (any, error) {
		label, err := ParseIssueAPITokenRequest(value)

		return map[string]string{"label": label}, err
	})
	checkRequests(t, "add Capability Key", requests.AddCapabilityKey, func(value schema.Value) (any, error) {
		keyID, err := ParseAddCapabilityKeyRequest(value)

		return map[string]string{"keyId": keyID}, err
	})
}

// The helpers below read a TypeScript response body back into the registry
// records Control would have built it from, so each serializer is checked
// against the exact bytes the admin client accepts.

func instant(t *testing.T, value schema.Value) time.Time {
	t.Helper()
	parsed, err := time.Parse("2006-01-02T15:04:05.000Z", value.Text)
	if err != nil {
		t.Fatalf("fixture timestamp %q: %v", value.Text, err)
	}

	return parsed
}

func optionalInstant(t *testing.T, value schema.Value) *time.Time {
	t.Helper()
	if value.Kind == schema.Undefined {
		return nil
	}
	parsed := instant(t, value)

	return &parsed
}

func spaceRecord(t *testing.T, value schema.Value) registry.SpaceRecord {
	t.Helper()
	policy, err := protocol.ParseSpacePolicy(value.Field("policy"))
	if err != nil {
		t.Fatalf("fixture policy: %v", err)
	}

	return registry.SpaceRecord{
		Policy:           policy,
		Status:           registry.Status(value.Field("status").Text),
		CreatedAt:        instant(t, value.Field("createdAt")),
		UpdatedAt:        instant(t, value.Field("updatedAt")),
		DecommissionedAt: optionalInstant(t, value.Field("decommissionedAt")),
	}
}

func apiToken(t *testing.T, value schema.Value) registry.APITokenSummary {
	t.Helper()

	return registry.APITokenSummary{
		ID:            int64(value.Field("id").Number),
		Label:         value.Field("label").Text,
		DisplayPrefix: value.Field("displayPrefix").Text,
		CreatedAt:     instant(t, value.Field("createdAt")),
		LastUsedAt:    optionalInstant(t, value.Field("lastUsedAt")),
		RevokedAt:     optionalInstant(t, value.Field("revokedAt")),
	}
}

func capabilityKey(t *testing.T, value schema.Value) registry.CapabilityKeySummary {
	t.Helper()

	return registry.CapabilityKeySummary{
		ID:         int64(value.Field("id").Number),
		KeyID:      value.Field("keyId").Text,
		AcceptedAt: instant(t, value.Field("acceptedAt")),
		DisabledAt: optionalInstant(t, value.Field("disabledAt")),
	}
}

func coverage(value schema.Value) DeploymentCoverage {
	result := DeploymentCoverage{
		DerivedValue:     value.Field("derivedValue").Text,
		MediaStoreSource: value.Field("mediaStoreSource").Text,
	}
	for _, item := range value.Field("uncovered").Items {
		result.Uncovered = append(result.Uncovered, item.Text)
	}

	return result
}

func checkResponses(t *testing.T, kind string, vectors []responseVector, marshal func(body schema.Value) ([]byte, error)) {
	t.Helper()
	if len(vectors) == 0 {
		t.Fatalf("%s: no vectors", kind)
	}

	for _, vector := range vectors {
		encoded, err := marshal(document(t, vector.Body))
		if err != nil {
			t.Fatalf("%s, %s: %v", kind, vector.Name, err)
		}
		if string(encoded) != vector.Body {
			t.Errorf("%s, %s:\n  got  %s\n  want %s", kind, vector.Name, encoded, vector.Body)
		}
	}
}

func TestResponseBodiesMatchTypeScript(t *testing.T) {
	responses := loadFixtures(t).Responses

	checkResponses(t, "overview", responses.Overview, func(body schema.Value) ([]byte, error) {
		overview := Overview{
			Generation: registry.Generation{
				Generation: int64(body.Field("generation").Number),
				UpdatedAt:  instant(t, body.Field("registryUpdatedAt")),
			},
			Coverage:    coverage(body.Field("coverage")),
			EdgeBaseURL: body.Field("edgeBaseUrl").Text,
		}
		for _, space := range body.Field("spaces").Items {
			overview.Spaces = append(overview.Spaces, spaceRecord(t, space))
		}
		if refresh := body.Field("edgeRefresh"); refresh.Kind != schema.Undefined {
			overview.EdgeRefresh = &EdgeRefresh{
				Generation:  int64(refresh.Field("generation").Number),
				RefreshedAt: instant(t, refresh.Field("refreshedAt")),
			}
		}

		return MarshalOverview(overview)
	})

	checkResponses(t, "Space detail", responses.SpaceDetail, func(body schema.Value) ([]byte, error) {
		detail := SpaceDetail{
			Generation:  int64(body.Field("generation").Number),
			Space:       spaceRecord(t, body.Field("space")),
			Coverage:    coverage(body.Field("coverage")),
			EdgeBaseURL: body.Field("edgeBaseUrl").Text,
		}
		for _, token := range body.Field("apiTokens").Items {
			detail.APITokens = append(detail.APITokens, apiToken(t, token))
		}
		for _, key := range body.Field("capabilityKeys").Items {
			detail.CapabilityKeys = append(detail.CapabilityKeys, capabilityKey(t, key))
		}
		for _, credential := range body.Field("resolverCredentials").Items {
			detail.ResolverCredentials = append(detail.ResolverCredentials, registry.ResolverCredentialSummary{
				ResolverID:  credential.Field("resolverId").Text,
				AccessKeyID: credential.Field("accessKeyId").Text,
				UpdatedAt:   instant(t, credential.Field("updatedAt")),
			})
		}

		return MarshalSpaceDetail(detail)
	})

	checkResponses(t, "Space mutation", responses.SpaceMutation, func(body schema.Value) ([]byte, error) {
		return MarshalSpaceMutation(registry.Mutation[registry.SpaceRecord]{
			Generation: int64(body.Field("generation").Number),
			Value:      spaceRecord(t, body.Field("space")),
		})
	})

	checkResponses(t, "resolver test result", responses.ResolverTestResult, func(body schema.Value) ([]byte, error) {
		result := ResolverTestResult{
			Outcome:     body.Field("outcome").Text,
			Message:     body.Field("message").Text,
			SourceID:    body.Field("sourceId").Text,
			Host:        body.Field("host").Text,
			ContentType: body.Field("contentType").Text,
		}
		if status := body.Field("status"); status.Kind != schema.Undefined {
			code := int(status.Number)
			result.Status = &code
		}
		if length := body.Field("contentLength"); length.Kind != schema.Undefined {
			size := int64(length.Number)
			result.ContentLength = &size
		}

		return MarshalResolverTestResult(result)
	})

	checkResponses(t, "issued API token", responses.IssuedAPIToken, func(body schema.Value) ([]byte, error) {
		return MarshalIssuedAPIToken(registry.Mutation[registry.IssuedAPIToken]{
			Generation: int64(body.Field("generation").Number),
			Value: registry.IssuedAPIToken{
				APITokenSummary: apiToken(t, body.Field("apiToken")),
				Token:           body.Field("secret").Text,
			},
		})
	})

	checkResponses(t, "API token mutation", responses.APITokenMutation, func(body schema.Value) ([]byte, error) {
		return MarshalAPITokenMutation(registry.Mutation[registry.APITokenSummary]{
			Generation: int64(body.Field("generation").Number),
			Value:      apiToken(t, body.Field("apiToken")),
		})
	})

	checkResponses(t, "issued Capability Key", responses.IssuedCapabilityKey, func(body schema.Value) ([]byte, error) {
		return MarshalIssuedCapabilityKey(registry.Mutation[registry.IssuedCapabilityKey]{
			Generation: int64(body.Field("generation").Number),
			Value: registry.IssuedCapabilityKey{
				CapabilityKeySummary: capabilityKey(t, body.Field("capabilityKey")),
				Key:                  body.Field("secret").Text,
			},
		})
	})

	checkResponses(t, "Capability Key mutation", responses.CapabilityKeyMutation, func(body schema.Value) ([]byte, error) {
		return MarshalCapabilityKeyMutation(registry.Mutation[registry.CapabilityKeySummary]{
			Generation: int64(body.Field("generation").Number),
			Value:      capabilityKey(t, body.Field("capabilityKey")),
		})
	})
}

func TestTimestampsKeepThreeFractionalDigits(t *testing.T) {
	whole := time.Date(2026, 12, 8, 9, 10, 11, 0, time.FixedZone("CET", 3600))
	body, err := MarshalAPITokenMutation(registry.Mutation[registry.APITokenSummary]{
		Generation: 1,
		Value:      registry.APITokenSummary{ID: 1, Label: "a", DisplayPrefix: "b", CreatedAt: whole},
	})
	if err != nil {
		t.Fatal(err)
	}

	const want = `{"generation":1,"apiToken":{"id":1,"label":"a","displayPrefix":"b","createdAt":"2026-12-08T08:10:11.000Z"}}`
	if string(body) != want {
		t.Errorf("got  %s\nwant %s", body, want)
	}
}
