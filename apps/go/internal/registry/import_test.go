package registry

import (
	"context"
	"errors"
	"strings"
	"testing"

	"shutter/internal/protocol"
	"shutter/internal/schema"
)

const (
	importToken = "sht_v1_0123456789abcdefghijklmnopqrstuvwxyzABCDE"
	importKey   = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
)

const importDocument = `{
  "schemaVersion": "v1",
  "spaces": [
    {
      "policy": {
        "id": "example-private",
        "routeClass": "private",
        "qualities": [75],
        "defaultQuality": 75,
        "allowedSourceOrigins": [{ "origin": "https://sources.example.com" }],
        "resolvers": []
      },
      "apiTokens": [{ "label": "cutover", "token": "` + importToken + `" }],
      "capabilityKeys": [{ "keyId": "cutover-key", "key": "` + importKey + `" }]
    }
  ]
}`

func parseImport(t *testing.T, document string) (Import, error) {
	t.Helper()

	decoded, err := schema.Decode([]byte(document))
	if err != nil {
		t.Fatalf("the test document is not JSON: %v", err)
	}

	return ParseImport(decoded)
}

func TestImportReadsBackPoliciesAPITokensAndCapabilityKeys(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	result, err := ImportDocument(ctx, test.registry, strings.NewReader(importDocument))
	if err != nil || result != (ImportResult{Generation: 3, SpaceCount: 1}) {
		t.Fatalf("import result %+v (%v)", result, err)
	}
	if !must[bool](t)(test.registry.VerifyAPIToken(ctx, "example-private", importToken)) {
		t.Fatal("the imported token did not verify")
	}

	snapshot := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx))
	key, found := snapshot.CapabilityKeys["example-private"].Lookup("cutover-key")
	if !found || len(snapshot.CapabilityKeys["example-private"]) != 1 || protocol.EncodeBase64URL(key) != importKey {
		t.Fatal("the imported Capability Key did not read back")
	}
	tokens := must[[]APITokenSummary](t)(test.registry.ListAPITokens(ctx, "example-private"))
	if len(tokens) != 1 || tokens[0].Label != "cutover" || tokens[0].DisplayPrefix != "supplied-token" {
		t.Fatalf("imported tokens %+v", tokens)
	}
}

func TestImportRejectsADocumentBeforeItWrites(t *testing.T) {
	space := func(policyExtra string, tokens string, keys string, spaceExtra string) string {
		return `{"policy": {"id": "one", "routeClass": "private", "qualities": [75], "defaultQuality": 75,
      "allowedSourceOrigins": [{"origin": "https://sources.example.com"}], "resolvers": []` + policyExtra + `},
      "apiTokens": ` + tokens + `, "capabilityKeys": ` + keys + spaceExtra + `}`
	}
	valid := space("", "[]", "[]", "")

	cases := []struct {
		name     string
		document string
		message  string
	}{
		{"an unknown top-level field", `{"schemaVersion": "v1", "spaces": [], "secret": "not allowed"}`, "registry import has unexpected fields"},
		{"no Spaces", `{"schemaVersion": "v1", "spaces": []}`, "registry import is not v1"},
		{"another version", `{"schemaVersion": "v2", "spaces": [` + valid + `]}`, "registry import is not v1"},
		{"no version", `{"spaces": [` + valid + `]}`, "registry import is not v1"},
		{"not an object", `[]`, "registry import has unexpected fields"},
		{"Spaces that are not a list", `{"schemaVersion": "v1", "spaces": {}}`, "Invalid input: expected array, received object"},
		{"an unknown Space field", `{"schemaVersion": "v1", "spaces": [` + space("", "[]", "[]", `, "token": "x"`) + `]}`, "spaces[] has unexpected fields"},
		{"an unknown policy field", `{"schemaVersion": "v1", "spaces": [` + space(`, "secret": "x"`, "[]", "[]", "") + `]}`, "Space policy contains missing or unknown fields"},
		{"an unknown token field", `{"schemaVersion": "v1", "spaces": [` + space("", `[{"label": "a", "token": "b", "hash": "c"}]`, "[]", "") + `]}`, `Unrecognized key: "hash"`},
		{"an unknown key field", `{"schemaVersion": "v1", "spaces": [` + space("", "[]", `[{"keyId": "k", "key": "`+importKey+`", "note": 1}]`, "") + `]}`, "capabilityKeys[] has unexpected fields"},
		{
			// An unknown field is reported ahead of an earlier defect.
			"an unknown field after another defect",
			`{"schemaVersion": "v2", "spaces": [` + space("", `[{"label": 1, "token": "b"}]`, `[{"keyId": "k", "key": "`+importKey+`", "note": 1}]`, "") + `]}`,
			"capabilityKeys[] has unexpected fields",
		},
		{"a key that is not 32 bytes", `{"schemaVersion": "v1", "spaces": [` + space("", "[]", `[{"keyId": "k", "key": "AAEC"}]`, "") + `]}`, "capabilityKeys[] is invalid"},
		{"a token label that is not text", `{"schemaVersion": "v1", "spaces": [` + space("", `[{"label": 1, "token": "b"}]`, "[]", "") + `]}`, "Invalid input: expected string, received number"},
		{"an invalid policy", `{"schemaVersion": "v1", "spaces": [{"policy": {"id": "One"}, "apiTokens": [], "capabilityKeys": []}]}`, "id must be a lowercase identifier"},
		{"repeated Space IDs", `{"schemaVersion": "v1", "spaces": [` + valid + `, ` + valid + `]}`, "registry import Space IDs must be unique"},
	}
	for _, testCase := range cases {
		_, err := parseImport(t, testCase.document)
		var refusal *ImportError
		if !errors.As(err, &refusal) || refusal.Message != testCase.message {
			t.Errorf("%s: got %v, want %q", testCase.name, err, testCase.message)
		}
	}

	test := newHarness(t)
	if _, err := ImportDocument(context.Background(), test.registry, strings.NewReader(`{"schemaVersion": "v1"`)); !errors.Is(err, schema.ErrSyntax) {
		t.Fatalf("a document that is not JSON: %v", err)
	}
	if generation := must[Generation](t)(test.registry.Generation(context.Background())); generation.Generation != 0 {
		t.Fatalf("a refused document moved the generation to %d", generation.Generation)
	}
}

func TestImportRollsBackEveryWriteWhenOneCredentialConflicts(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	input := Import{}
	for _, policy := range []protocol.SpacePolicy{publicPolicy, privatePolicy} {
		input.Spaces = append(input.Spaces, ImportSpace{
			Policy:    policy,
			APITokens: []ImportToken{{Label: "duplicate", Token: suppliedToken}},
		})
	}

	_, err := ImportRegistry(ctx, test.registry, input)
	expectCode(t, err, CodeConflict)
	if err.Error() != "the API token already exists" {
		t.Fatalf("message %q", err.Error())
	}
	if records := must[[]SpaceRecord](t)(test.registry.ListSpaces(ctx)); len(records) != 0 {
		t.Fatalf("%d Spaces survived a failed import", len(records))
	}
	if snapshot := must[*EdgeSnapshot](t)(test.registry.LoadEdgeSnapshot(ctx)); snapshot.Generation != 0 {
		t.Fatalf("a failed import reached generation %d", snapshot.Generation)
	}
}

func TestImportRefusesAnS3ResolverBecauseAnImportCarriesNoCredential(t *testing.T) {
	test := newHarness(t)
	ctx := context.Background()

	_, err := ImportRegistry(ctx, test.registry, Import{Spaces: []ImportSpace{{Policy: bucketedPolicy(bucket("bucket", "{key}"))}}})
	expectCode(t, err, CodeInvalid)
	if records := must[[]SpaceRecord](t)(test.registry.ListSpaces(ctx)); len(records) != 0 {
		t.Fatal("a refused import left a Space")
	}
}
