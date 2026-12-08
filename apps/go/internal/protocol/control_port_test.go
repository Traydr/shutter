package protocol

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"shutter/internal/schema"
)

// controlFixtures is testdata/control-port.json, generated from the TypeScript
// protocol by packages/testkit. Its expected values are TypeScript's answers.
type controlFixtures struct {
	Policies    []schemaVector `json:"policies"`
	OriginRules []schemaVector `json:"originRules"`
	Resolvers   []schemaVector `json:"resolvers"`

	URLTemplates []struct {
		Template string `json:"template"`
		Parsed   *struct {
			HostLabels      []fixturePart `json:"hostLabels"`
			PathSegments    []fixturePart `json:"pathSegments"`
			Placeholders    []string      `json:"placeholders"`
			HostPlaceholder *string       `json:"hostPlaceholder"`
		} `json:"parsed"`
		Error *string `json:"error"`
	} `json:"urlTemplates"`
	KeyTemplates []struct {
		Template string `json:"template"`
		Parsed   *struct {
			Segments     []fixturePart `json:"segments"`
			Placeholders []string      `json:"placeholders"`
		} `json:"parsed"`
		Error *string `json:"error"`
	} `json:"keyTemplates"`
	References []struct {
		Resolver  string   `json:"resolver"`
		Segments  []string `json:"segments"`
		Reference *struct {
			SourceID string   `json:"sourceId"`
			Values   []string `json:"values"`
		} `json:"reference"`
	} `json:"references"`
	Expansions []struct {
		Resolver       string   `json:"resolver"`
		Values         []string `json:"values"`
		PublicLocation *string  `json:"publicLocation"`
		S3Location     *struct {
			Key string `json:"key"`
			URL string `json:"url"`
		} `json:"s3Location"`
		OriginPrefixes []string `json:"originPrefixes"`
	} `json:"expansions"`
	URIComponents  [][2]string `json:"uriComponents"`
	CapabilityKeys []struct {
		Value   string  `json:"value"`
		Hex     *string `json:"hex"`
		Encoded *string `json:"encoded"`
	} `json:"capabilityKeys"`
	CacheIdentities []struct {
		SpaceID            string            `json:"spaceId"`
		SourceID           string            `json:"sourceId"`
		MasterKeys         map[string]string `json:"masterKeys"`
		MasterPurgePrefix  string            `json:"masterPurgePrefix"`
		CachePurgePrefixes map[string]string `json:"cachePurgePrefixes"`
		CacheTag           string            `json:"cacheTag"`
		R2Keys             []struct {
			RouteClass string  `json:"routeClass"`
			Master     *string `json:"master"`
			Width      int     `json:"width"`
			Quality    int     `json:"quality"`
			Key        string  `json:"key"`
		} `json:"r2Keys"`
	} `json:"cacheIdentities"`
	CapabilityIssues []struct {
		Name      string        `json:"name"`
		Claims    fixtureClaims `json:"claims"`
		KeyID     string        `json:"kid"`
		KeyHex    string        `json:"keyHex"`
		IVHex     string        `json:"ivHex"`
		Token     *string       `json:"token"`
		ErrorCode *string       `json:"errorCode"`
	} `json:"capabilityIssues"`
	CapabilityVerifications []struct {
		Name                 string            `json:"name"`
		Token                string            `json:"token"`
		SpaceID              string            `json:"spaceId"`
		ExpectedPurpose      string            `json:"expectedPurpose"`
		Keys                 map[string]string `json:"keys"`
		Now                  int64             `json:"now"`
		AllowedSourceOrigins []fixtureRule     `json:"allowedSourceOrigins"`
		ExpectedSourceID     *string           `json:"expectedSourceId"`
		ExpectedKind         *string           `json:"expectedKind"`
		Claims               *fixtureClaims    `json:"claims"`
		ErrorCode            *string           `json:"errorCode"`
		Port                 string            `json:"port"`
	} `json:"capabilityVerifications"`
	Edge struct {
		ServingGenerationHeader string              `json:"servingGenerationHeader"`
		ReportHeader            string              `json:"reportHeader"`
		ServingGenerations      [][]json.RawMessage `json:"servingGenerations"`
		RefreshReports          []struct {
			Input      string  `json:"input"`
			Generation *int64  `json:"generation"`
			Error      *string `json:"error"`
		} `json:"refreshReports"`
		Snapshots []struct {
			Name           string              `json:"name"`
			Generation     int64               `json:"generation"`
			GeneratedAt    string              `json:"generatedAt"`
			Spaces         []string            `json:"spaces"`
			CapabilityKeys [][]json.RawMessage `json:"capabilityKeys"`
			Body           string              `json:"body"`
		} `json:"snapshots"`
	} `json:"edge"`
	Wire struct {
		Submissions      []wireVector `json:"submissions"`
		SubmissionsV2    []wireVector `json:"submissionsV2"`
		Heartbeats       []wireVector `json:"heartbeats"`
		Completions      []wireVector `json:"completions"`
		Failures         []wireVector `json:"failures"`
		WakeReplies      []wireVector `json:"wakeReplies"`
		OptimizeRequests []wireVector `json:"optimizeRequests"`
		ResolveRequests  []wireVector `json:"resolveRequests"`
	} `json:"wire"`
	JobRepresentations []struct {
		Status      string  `json:"status"`
		FailureCode *string `json:"failureCode"`
		Master      *struct {
			SourceID string `json:"sourceId"`
			Kind     string `json:"kind"`
			Width    int64  `json:"width"`
			Height   int64  `json:"height"`
		} `json:"master"`
		Body string `json:"body"`
	} `json:"jobRepresentations"`
	FailureActions   map[string]string `json:"failureActions"`
	ResolveResponses []struct {
		Locator   string `json:"locator"`
		ExpiresAt string `json:"expiresAt"`
		Body      string `json:"body"`
	} `json:"resolveResponses"`
	ExecutorClaims []struct {
		SpaceID              string        `json:"spaceId"`
		SourceID             string        `json:"sourceId"`
		Kind                 string        `json:"kind"`
		Locator              string        `json:"locator"`
		OutputKey            string        `json:"outputKey"`
		ProcessingToken      string        `json:"processingToken"`
		ExecutionCycle       int64         `json:"executionCycle"`
		AttemptNumber        int64         `json:"attemptNumber"`
		AllowedSourceOrigins []fixtureRule `json:"allowedSourceOrigins"`
		Body                 string        `json:"body"`
	} `json:"executorClaims"`
}

type fixtureIssue struct {
	Code    string   `json:"code"`
	Path    []string `json:"path"`
	Message string   `json:"message"`
}

type schemaVector struct {
	Name   string        `json:"name"`
	Input  string        `json:"input"`
	Output *string       `json:"output"`
	Issue  *fixtureIssue `json:"issue"`
	Port   string        `json:"port"`
}

type wireVector struct {
	Name   string  `json:"name"`
	Input  string  `json:"input"`
	Output *string `json:"output"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type fixturePart struct {
	Placeholder bool   `json:"placeholder"`
	Value       string `json:"value"`
}

type fixtureClaims struct {
	SpaceID   string `json:"space_id"`
	SourceID  string `json:"source_id"`
	Purpose   string `json:"purpose"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
	Locator   string `json:"locator"`
	Kind      string `json:"kind"`
}

func (claims fixtureClaims) protocol() SourceCapabilityClaims {
	return SourceCapabilityClaims{
		SpaceID:   claims.SpaceID,
		SourceID:  claims.SourceID,
		Purpose:   CapabilityPurpose(claims.Purpose),
		IssuedAt:  claims.IssuedAt,
		ExpiresAt: claims.ExpiresAt,
		Locator:   claims.Locator,
		Kind:      PreviewKind(claims.Kind),
	}
}

func loadControlFixtures(t *testing.T) controlFixtures {
	t.Helper()
	data, err := os.ReadFile("testdata/control-port.json")
	if err != nil {
		t.Fatal(err)
	}

	var fixtures controlFixtures
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fixtures); err != nil {
		t.Fatal(err)
	}
	if len(fixtures.Policies) == 0 || len(fixtures.CapabilityVerifications) == 0 || len(fixtures.Wire.OptimizeRequests) == 0 {
		t.Fatal("fixtures are empty")
	}

	return fixtures
}

func decodeDocument(t *testing.T, text string) schema.Value {
	t.Helper()
	value, err := schema.Decode([]byte(text))
	if err != nil {
		t.Fatalf("fixture document %q is not JSON: %v", text, err)
	}

	return value
}

func mustHex(t *testing.T, text string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}

	return decoded
}

func pathText(path schema.Path) []string {
	out := make([]string, len(path))
	for index, segment := range path {
		out[index] = fmt.Sprint(segment)
	}

	return out
}

// checkSchemaVector asserts a parse reports TypeScript's first issue, or
// produces a value that serializes to TypeScript's output.
func checkSchemaVector(t *testing.T, vector schemaVector, read func(parse *schema.Parse, value schema.Value) any) {
	t.Helper()

	parse := &schema.Parse{}
	output := read(parse, decodeDocument(t, vector.Input))
	issue := parse.Issue()

	if vector.Port == "stricter" {
		if vector.Output == nil {
			t.Errorf("%s: a stricter vector must be one TypeScript accepts", vector.Name)
		}
		if issue == nil {
			t.Errorf("%s: accepted, but the Go port is expected to refuse it", vector.Name)
		}

		return
	}

	if vector.Issue != nil {
		if issue == nil {
			t.Errorf("%s: accepted, TypeScript reports %q", vector.Name, vector.Issue.Message)

			return
		}
		if issue.Code != vector.Issue.Code || issue.Message != vector.Issue.Message || !slices.Equal(pathText(issue.Path), vector.Issue.Path) {
			t.Errorf("%s: issue = %s %v %q, TypeScript reports %s %v %q",
				vector.Name, issue.Code, pathText(issue.Path), issue.Message,
				vector.Issue.Code, vector.Issue.Path, vector.Issue.Message)
		}

		return
	}

	if issue != nil {
		t.Errorf("%s: refused with %q, TypeScript accepts it", vector.Name, issue.Message)

		return
	}
	encoded, err := MarshalJS(output)
	if err != nil {
		t.Fatalf("%s: %v", vector.Name, err)
	}
	if string(encoded) != *vector.Output {
		t.Errorf("%s:\n  got  %s\n  want %s", vector.Name, encoded, *vector.Output)
	}
}

func TestSpacePolicyParsingMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).Policies {
		checkSchemaVector(t, vector, func(parse *schema.Parse, value schema.Value) any {
			return ReadSpacePolicy(parse, value, nil)
		})

		// The exported entry point reports the same first message.
		_, err := ParseSpacePolicy(decodeDocument(t, vector.Input))
		var refused *PolicyError
		switch {
		case vector.Port == "stricter":
		case vector.Issue == nil && err != nil:
			t.Errorf("%s: ParseSpacePolicy refused: %v", vector.Name, err)
		case vector.Issue != nil && (!errors.As(err, &refused) || refused.Message != vector.Issue.Message):
			t.Errorf("%s: ParseSpacePolicy error = %v, want %q", vector.Name, err, vector.Issue.Message)
		}
	}
}

func TestAcceptedPoliciesSurviveRevalidation(t *testing.T) {
	for _, vector := range loadControlFixtures(t).Policies {
		if vector.Output == nil || vector.Port == "stricter" {
			continue
		}

		policy, err := ParseSpacePolicy(decodeDocument(t, vector.Input))
		if err != nil {
			t.Fatalf("%s: %v", vector.Name, err)
		}
		again, err := policy.Revalidate()
		if err != nil {
			t.Errorf("%s: revalidation refused a canonical policy: %v", vector.Name, err)

			continue
		}
		if !reflect.DeepEqual(policy, again) {
			t.Errorf("%s: revalidation changed the policy:\n  %#v\n  %#v", vector.Name, policy, again)
		}
	}
}

func TestSourceOriginRuleParsingMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).OriginRules {
		checkSchemaVector(t, vector, func(parse *schema.Parse, value schema.Value) any {
			return ReadSourceOriginRules(parse, value, nil)
		})
	}
}

func TestResolverParsingMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).Resolvers {
		checkSchemaVector(t, vector, func(parse *schema.Parse, value schema.Value) any {
			return ReadResolver(parse, value, nil)
		})
	}
}

func parts(fixtures []fixturePart) []TemplatePart {
	converted := make([]TemplatePart, 0, len(fixtures))
	for _, part := range fixtures {
		converted = append(converted, TemplatePart(part))
	}

	return converted
}

func templateMessage(err error) string {
	var violation *TemplateError
	if errors.As(err, &violation) {
		return violation.Message
	}

	return ""
}

func TestURLTemplateParsingMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).URLTemplates {
		template, err := ParseURLTemplate(vector.Template)
		if vector.Parsed == nil {
			if templateMessage(err) != *vector.Error {
				t.Errorf("%q: error = %v, want %q", vector.Template, err, *vector.Error)
			}

			continue
		}
		if err != nil {
			t.Errorf("%q: refused: %v", vector.Template, err)

			continue
		}

		hostPlaceholder := ""
		if vector.Parsed.HostPlaceholder != nil {
			hostPlaceholder = *vector.Parsed.HostPlaceholder
		}
		want := URLTemplate{
			HostLabels:      parts(vector.Parsed.HostLabels),
			PathSegments:    parts(vector.Parsed.PathSegments),
			Placeholders:    vector.Parsed.Placeholders,
			HostPlaceholder: hostPlaceholder,
		}
		if !reflect.DeepEqual(template, want) {
			t.Errorf("%q:\n  got  %#v\n  want %#v", vector.Template, template, want)
		}
	}
}

func TestKeyTemplateParsingMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).KeyTemplates {
		template, err := ParseKeyTemplate(vector.Template)
		if vector.Parsed == nil {
			if templateMessage(err) != *vector.Error {
				t.Errorf("%q: error = %v, want %q", vector.Template, err, *vector.Error)
			}

			continue
		}
		if err != nil {
			t.Errorf("%q: refused: %v", vector.Template, err)

			continue
		}

		want := KeyTemplate{Segments: parts(vector.Parsed.Segments), Placeholders: vector.Parsed.Placeholders}
		if !reflect.DeepEqual(template, want) {
			t.Errorf("%q:\n  got  %#v\n  want %#v", vector.Template, template, want)
		}
	}
}

func fixtureResolver(t *testing.T, text string) Resolver {
	t.Helper()
	resolver, err := ParseResolver(decodeDocument(t, text))
	if err != nil {
		t.Fatalf("fixture resolver %s: %v", text, err)
	}

	return resolver
}

func TestSourceReferenceParsingMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).References {
		reference, accepted := ParseSourceReference(fixtureResolver(t, vector.Resolver), vector.Segments)
		if vector.Reference == nil {
			if accepted {
				t.Errorf("%s %q: accepted, TypeScript refuses", vector.Resolver, vector.Segments)
			}

			continue
		}
		if !accepted || reference.SourceID != vector.Reference.SourceID || !slices.Equal(reference.Values, vector.Reference.Values) {
			t.Errorf("%s %q: got %v %#v, want %#v", vector.Resolver, vector.Segments, accepted, reference, *vector.Reference)
		}
	}
}

func TestResolverExpansionMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).Expansions {
		resolver := fixtureResolver(t, vector.Resolver)
		name := fmt.Sprintf("%s %q", vector.Resolver, vector.Values)

		prefixes, err := ResolverOriginPrefixes(resolver)
		if err != nil || !slices.Equal(prefixes, vector.OriginPrefixes) {
			t.Errorf("%s: origin prefixes = %q (%v), want %q", name, prefixes, err, vector.OriginPrefixes)
		}

		if resolver.Type == ResolverS3 {
			location, err := ExpandS3Resolver(resolver, vector.Values)
			switch {
			case vector.S3Location == nil && err == nil:
				t.Errorf("%s: expanded to %#v, TypeScript refuses", name, location)
			case vector.S3Location != nil && (err != nil || location.Key != vector.S3Location.Key || location.URL != vector.S3Location.URL):
				t.Errorf("%s: got %#v (%v), want %#v", name, location, err, *vector.S3Location)
			}
			if _, err := ExpandPublicResolver(resolver, vector.Values); err == nil {
				t.Errorf("%s: an s3 resolver has no public location", name)
			}

			continue
		}

		location, err := ExpandPublicResolver(resolver, vector.Values)
		switch {
		case vector.PublicLocation == nil && err == nil:
			t.Errorf("%s: expanded to %q, TypeScript refuses", name, location)
		case vector.PublicLocation != nil && (err != nil || location != *vector.PublicLocation):
			t.Errorf("%s: got %q (%v), want %q", name, location, err, *vector.PublicLocation)
		}
	}
}

func TestEncodeURIComponentMatchesJavaScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).URIComponents {
		if got := EncodeURIComponent(vector[0]); got != vector[1] {
			t.Errorf("EncodeURIComponent(%q) = %q, want %q", vector[0], got, vector[1])
		}
	}
}

func TestCapabilityKeyDecodingMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).CapabilityKeys {
		key, err := DecodeCapabilityKey(vector.Value)
		if vector.Hex == nil {
			if err == nil {
				t.Errorf("%q: decoded, TypeScript refuses", vector.Value)
			}

			continue
		}
		if err != nil || hex.EncodeToString(key) != *vector.Hex {
			t.Errorf("%q: got %x (%v), want %s", vector.Value, key, err, *vector.Hex)

			continue
		}
		if encoded, err := EncodeCapabilityKey(key); err != nil || encoded != *vector.Encoded {
			t.Errorf("%q: encoded as %q (%v), want %q", vector.Value, encoded, err, *vector.Encoded)
		}
	}
}

func TestCacheNamesMatchTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).CacheIdentities {
		for _, kind := range []PreviewKind{KindVideo, KindPDF} {
			if got := MasterPreviewKey(vector.SpaceID, vector.SourceID, kind); got != vector.MasterKeys[string(kind)] {
				t.Errorf("master key = %q, want %q", got, vector.MasterKeys[string(kind)])
			}
		}
		if got := MasterPurgePrefix(vector.SpaceID, vector.SourceID); got != vector.MasterPurgePrefix {
			t.Errorf("master purge prefix = %q, want %q", got, vector.MasterPurgePrefix)
		}
		for _, routeClass := range []RouteClass{RoutePublic, RoutePrivate} {
			if got := R2CachePurgePrefix(routeClass, vector.SpaceID, vector.SourceID); got != vector.CachePurgePrefixes[string(routeClass)] {
				t.Errorf("cache purge prefix = %q, want %q", got, vector.CachePurgePrefixes[string(routeClass)])
			}
		}
		if got := SourceCacheTag(vector.SpaceID, vector.SourceID); got != vector.CacheTag {
			t.Errorf("cache tag = %q, want %q", got, vector.CacheTag)
		}
		for _, entry := range vector.R2Keys {
			master := PreviewKind("")
			if entry.Master != nil {
				master = PreviewKind(*entry.Master)
			}
			got := R2CacheKey(RouteClass(entry.RouteClass), vector.SpaceID, vector.SourceID, master, entry.Width, entry.Quality)
			if got != entry.Key {
				t.Errorf("cache key = %q, want %q", got, entry.Key)
			}
		}
	}
}

func codeText(err error) string {
	if code, known := CodeOf(err); known {
		return string(code)
	}
	if err != nil {
		return "unclassified: " + err.Error()
	}

	return ""
}

func TestCapabilityIssuanceMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).CapabilityIssues {
		token, err := IssueSourceCapabilityWithIV(
			vector.Claims.protocol(), vector.KeyID, mustHex(t, vector.KeyHex), mustHex(t, vector.IVHex),
		)
		if vector.Token == nil {
			if codeText(err) != *vector.ErrorCode {
				t.Errorf("%s: error = %q, want %q", vector.Name, codeText(err), *vector.ErrorCode)
			}

			continue
		}
		if err != nil || token != *vector.Token {
			t.Errorf("%s:\n  got  %s (%v)\n  want %s", vector.Name, token, err, *vector.Token)
		}
	}
}

func TestCapabilityVerificationMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).CapabilityVerifications {
		keys := CapabilityKeyMap{}
		for keyID, key := range vector.Keys {
			keys[keyID] = mustHex(t, key)
		}
		options := VerifyCapabilityOptions{
			SpaceID:              vector.SpaceID,
			ExpectedPurpose:      CapabilityPurpose(vector.ExpectedPurpose),
			Keys:                 keys,
			Now:                  vector.Now,
			AllowedSourceOrigins: rules(vector.AllowedSourceOrigins),
			ExpectedSourceID:     vector.ExpectedSourceID,
		}
		if vector.ExpectedKind != nil {
			options.ExpectedKind = PreviewKind(*vector.ExpectedKind)
		}

		claims, err := VerifySourceCapability(vector.Token, options)
		switch {
		case vector.Port == "stricter":
			if vector.Claims == nil {
				t.Errorf("%s: a stricter vector must be one TypeScript accepts", vector.Name)
			}
			if codeText(err) != string(CodeLocatorNotAllowed) {
				t.Errorf("%s: error = %q, the Go port is expected to refuse the locator", vector.Name, codeText(err))
			}
		case vector.Claims == nil:
			if codeText(err) != *vector.ErrorCode {
				t.Errorf("%s: error = %q, want %q", vector.Name, codeText(err), *vector.ErrorCode)
			}
		case err != nil:
			t.Errorf("%s: refused with %q, TypeScript accepts it", vector.Name, codeText(err))
		case claims != vector.Claims.protocol():
			t.Errorf("%s:\n  got  %#v\n  want %#v", vector.Name, claims, vector.Claims.protocol())
		}
	}
}

func TestIssuedCapabilitiesVerify(t *testing.T) {
	key := make([]byte, CapabilityKeyBytes)
	for index := range key {
		key[index] = byte(index * 7)
	}
	claims := SourceCapabilityClaims{
		SpaceID:   "example-private",
		SourceID:  "uploads/a&b <c>",
		Purpose:   PurposePreviewJob,
		IssuedAt:  1_800_000_000,
		ExpiresAt: 1_800_000_600,
		Locator:   "https://uploads.example.com/a.mp4?x=1&y=<2>",
		Kind:      KindVideo,
	}

	first, err := IssueSourceCapability(claims, "key-1", key)
	if err != nil {
		t.Fatal(err)
	}
	second, err := IssueSourceCapability(claims, "key-1", key)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("two capabilities for the same claims share an IV")
	}

	verified, err := VerifySourceCapability(first, VerifyCapabilityOptions{
		SpaceID:              claims.SpaceID,
		ExpectedPurpose:      PurposePreviewJob,
		Keys:                 CapabilityKeyMap{"key-1": key},
		Now:                  claims.IssuedAt + 1,
		AllowedSourceOrigins: []SourceOriginRule{{Origin: "https://uploads.example.com"}},
		ExpectedSourceID:     &claims.SourceID,
		ExpectedKind:         KindVideo,
	})
	if err != nil || verified != claims {
		t.Fatalf("verified = %#v (%v), want %#v", verified, err, claims)
	}

	if _, err := VerifySourceCapability(first, VerifyCapabilityOptions{
		SpaceID:         claims.SpaceID,
		ExpectedPurpose: PurposePreviewJob,
		Now:             claims.IssuedAt + 1,
	}); codeText(err) != string(CodeUnknownKey) {
		t.Fatalf("verification without keys = %q, want unknown_key", codeText(err))
	}
}

func TestEdgeHeadersMatchTypeScript(t *testing.T) {
	fixtures := loadControlFixtures(t).Edge
	if fixtures.ServingGenerationHeader != EdgeServingGenerationHeader || fixtures.ReportHeader != EdgeRefreshReportHeader {
		t.Errorf("edge headers = %q, %q", fixtures.ServingGenerationHeader, fixtures.ReportHeader)
	}

	for _, vector := range fixtures.ServingGenerations {
		var value string
		var want *int64
		if err := json.Unmarshal(vector[0], &value); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(vector[1], &want); err != nil {
			t.Fatal(err)
		}

		generation, ok := ParseEdgeServingGeneration(value)
		switch {
		case want == nil && ok:
			t.Errorf("serving generation %q = %d, TypeScript refuses", value, generation)
		case want != nil && (!ok || generation != *want):
			t.Errorf("serving generation %q = %d %v, want %d", value, generation, ok, *want)
		}
	}
}

func TestEdgeRefreshReportParsingMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).Edge.RefreshReports {
		generation, err := ParseEdgeConfigRefreshReport(decodeDocument(t, vector.Input))
		if vector.Generation == nil {
			var refused *EdgeConfigError
			if !errors.As(err, &refused) || refused.Message != *vector.Error {
				t.Errorf("%s: error = %v, want %q", vector.Input, err, *vector.Error)
			}

			continue
		}
		if err != nil || generation != *vector.Generation {
			t.Errorf("%s: generation = %d (%v), want %d", vector.Input, generation, err, *vector.Generation)
		}
	}
}

func TestEdgeSnapshotSerializationMatchesTypeScript(t *testing.T) {
	for _, vector := range loadControlFixtures(t).Edge.Snapshots {
		snapshot := EdgeConfigSnapshot{Generation: vector.Generation, CapabilityKeys: map[string][]EdgeCapabilityKey{}}
		for _, text := range vector.Spaces {
			policy, err := ParseSpacePolicy(decodeDocument(t, text))
			if err != nil {
				t.Fatalf("%s: fixture policy: %v", vector.Name, err)
			}
			snapshot.Spaces = append(snapshot.Spaces, policy)
		}
		for _, entry := range vector.CapabilityKeys {
			var spaceID string
			var keys [][2]string
			if err := json.Unmarshal(entry[0], &spaceID); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(entry[1], &keys); err != nil {
				t.Fatal(err)
			}
			for _, key := range keys {
				snapshot.CapabilityKeys[spaceID] = append(snapshot.CapabilityKeys[spaceID], EdgeCapabilityKey{KeyID: key[0], Key: mustHex(t, key[1])})
			}
		}

		generatedAt, err := time.Parse(time.RFC3339Nano, vector.GeneratedAt)
		if err != nil {
			t.Fatal(err)
		}
		body, err := SerializeEdgeConfigSnapshot(snapshot, generatedAt)
		if err != nil {
			t.Fatalf("%s: %v", vector.Name, err)
		}
		if string(body) != vector.Body {
			t.Errorf("%s:\n  got  %s\n  want %s", vector.Name, body, vector.Body)
		}
	}
}

// checkWireVector asserts a wire parser reports TypeScript's error, or
// produces a value that serializes to TypeScript's output.
func checkWireVector(t *testing.T, kind string, vector wireVector, parse func(value schema.Value) (any, error)) {
	t.Helper()

	output, err := parse(decodeDocument(t, vector.Input))
	if vector.Error != nil {
		var refused *Error
		if !errors.As(err, &refused) || string(refused.Code) != vector.Error.Code || refused.Message != vector.Error.Message {
			t.Errorf("%s, %s: error = %v, want %s %q", kind, vector.Name, err, vector.Error.Code, vector.Error.Message)
		}

		return
	}
	if err != nil {
		t.Errorf("%s, %s: refused: %v", kind, vector.Name, err)

		return
	}

	encoded, err := MarshalJS(output)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != *vector.Output {
		t.Errorf("%s, %s:\n  got  %s\n  want %s", kind, vector.Name, encoded, *vector.Output)
	}
}

type fixtureOptimizeInput struct {
	Type       OptimizeInputType `json:"type"`
	ResolverID string            `json:"resolverId,omitempty"`
	Reference  []string          `json:"reference,omitempty"`
	SourceURL  string            `json:"sourceUrl,omitempty"`
	SourceID   string            `json:"sourceId,omitempty"`
	Kind       PreviewKind       `json:"kind,omitempty"`
}

func TestWireParsingMatchesTypeScript(t *testing.T) {
	wire := loadControlFixtures(t).Wire

	for _, vector := range wire.Submissions {
		checkWireVector(t, "submission", vector, func(value schema.Value) (any, error) {
			sourceCapability, err := ParsePreviewJobSubmission(value)

			return map[string]string{"sourceCapability": sourceCapability}, err
		})
	}
	for _, vector := range wire.SubmissionsV2 {
		checkWireVector(t, "v2 submission", vector, func(value schema.Value) (any, error) {
			return nil, ParsePreviewJobSubmissionV2(value)
		})
	}
	for _, vector := range wire.Heartbeats {
		checkWireVector(t, "heartbeat", vector, func(value schema.Value) (any, error) {
			processingToken, err := ParseExecutorHeartbeatRequest(value)

			return map[string]string{"processingToken": processingToken}, err
		})
	}
	for _, vector := range wire.Completions {
		checkWireVector(t, "completion", vector, func(value schema.Value) (any, error) {
			request, err := ParseExecutorCompleteRequest(value)

			return struct {
				ProcessingToken string `json:"processingToken"`
				MasterKey       string `json:"masterKey"`
				Width           int64  `json:"width"`
				Height          int64  `json:"height"`
				Format          string `json:"format"`
				ObjectETag      string `json:"objectEtag"`
			}{request.ProcessingToken, request.MasterKey, request.Width, request.Height, MasterPreviewFormat, request.ObjectETag}, err
		})
	}
	for _, vector := range wire.Failures {
		checkWireVector(t, "failure", vector, func(value schema.Value) (any, error) {
			request, err := ParseExecutorFailRequest(value)

			return struct {
				ProcessingToken string      `json:"processingToken"`
				Retryable       bool        `json:"retryable"`
				Code            FailureCode `json:"code,omitempty"`
			}{request.ProcessingToken, request.Retryable, request.Code}, err
		})
	}
	for _, vector := range wire.WakeReplies {
		checkWireVector(t, "wake reply", vector, func(value schema.Value) (any, error) {
			result, err := ParseExecutorWakeReply(value)

			return map[string]InvocationResult{"result": result}, err
		})
	}
	for _, vector := range wire.OptimizeRequests {
		checkWireVector(t, "optimize request", vector, func(value schema.Value) (any, error) {
			request, err := ParseOptimizeRequest(value)

			return struct {
				SpaceID string               `json:"spaceId"`
				Input   fixtureOptimizeInput `json:"input"`
				Width   int64                `json:"width"`
				Quality int64                `json:"quality"`
			}{request.SpaceID, fixtureOptimizeInput(request.Input), request.Width, request.Quality}, err
		})
	}
	for _, vector := range wire.ResolveRequests {
		checkWireVector(t, "resolve request", vector, func(value schema.Value) (any, error) {
			request, err := ParseResolveRequest(value)

			return struct {
				SpaceID    string   `json:"spaceId"`
				ResolverID string   `json:"resolverId"`
				Reference  []string `json:"reference"`
			}{request.SpaceID, request.ResolverID, request.Reference}, err
		})
	}
}

func TestJobRepresentationsMatchTypeScript(t *testing.T) {
	fixtures := loadControlFixtures(t)
	if len(fixtures.FailureActions) != len(failureActions) {
		t.Errorf("TypeScript knows %d failure codes, Go knows %d", len(fixtures.FailureActions), len(failureActions))
	}
	for code, action := range fixtures.FailureActions {
		if got, known := FailureAction(FailureCode(code)); !known || got != action {
			t.Errorf("FailureAction(%s) = %q %v, want %q", code, got, known, action)
		}
	}

	for _, vector := range fixtures.JobRepresentations {
		var representation JobRepresentation
		switch {
		case vector.Master != nil:
			representation = ReadyJob(vector.Master.SourceID, PreviewKind(vector.Master.Kind), vector.Master.Width, vector.Master.Height)
		case vector.FailureCode != nil:
			representation = FailedJob(FailureCode(*vector.FailureCode))
		default:
			representation = ActiveJob(JobStatus(vector.Status))
		}

		encoded, err := MarshalJS(representation)
		if err != nil {
			t.Fatal(err)
		}
		if string(encoded) != vector.Body {
			t.Errorf("job representation:\n  got  %s\n  want %s", encoded, vector.Body)
		}
		if active := vector.Status == "pending" || vector.Status == "processing"; representation.Active() != active {
			t.Errorf("%s: Active() = %v", vector.Status, representation.Active())
		}
	}

	if got, _ := MarshalJS(FailedJob("exploded")); string(got) != `{"status":"failed","failure":{"code":"internal_invariant","action":"contact_operator"}}` {
		t.Errorf("an unknown failure code is reported as %s", got)
	}
}

func TestResponseBodiesMatchTypeScript(t *testing.T) {
	fixtures := loadControlFixtures(t)

	for _, vector := range fixtures.ResolveResponses {
		expiresAt, err := time.Parse(time.RFC3339Nano, vector.ExpiresAt)
		if err != nil {
			t.Fatal(err)
		}
		body, err := MarshalResolveResponse(vector.Locator, expiresAt)
		if err != nil || string(body) != vector.Body {
			t.Errorf("resolve response:\n  got  %s (%v)\n  want %s", body, err, vector.Body)
		}
	}

	for _, vector := range fixtures.ExecutorClaims {
		body, err := MarshalJS(ExecutorClaimResponse{
			SpaceID:              vector.SpaceID,
			SourceID:             vector.SourceID,
			Kind:                 PreviewKind(vector.Kind),
			Locator:              vector.Locator,
			OutputKey:            vector.OutputKey,
			ProcessingToken:      vector.ProcessingToken,
			ExecutionCycle:       vector.ExecutionCycle,
			AttemptNumber:        vector.AttemptNumber,
			AllowedSourceOrigins: rules(vector.AllowedSourceOrigins),
		})
		if err != nil || string(body) != vector.Body {
			t.Errorf("executor claim:\n  got  %s (%v)\n  want %s", body, err, vector.Body)

			continue
		}

		// The Go Executors read the body Control writes.
		claim, err := ParseExecutorClaim(body)
		if err != nil || claim.SpaceID != vector.SpaceID || claim.Locator != vector.Locator {
			t.Errorf("executor claim does not parse back: %#v (%v)", claim, err)
		}
	}
}

func TestMarshalJSWritesStringsLikeJSONStringify(t *testing.T) {
	cases := map[string]string{
		"a&b<c>":           `"a&b<c>"`,
		"line\u2028sep":    "\"line\u2028sep\"",
		"para\u2029sep":    "\"para\u2029sep\"",
		`back\u2028slash`:  `"back\\u2028slash"`,
		"quote\"tab\tnl\n": `"quote\"tab\tnl\n"`,
		"\b\f\x01\x7f":     "\"\\b\\f\\u0001\x7f\"",
		"é😀":               `"é😀"`,
	}
	for input, want := range cases {
		got, err := MarshalJS(input)
		if err != nil || string(got) != want {
			t.Errorf("MarshalJS(%q) = %s (%v), want %s", input, got, err, want)
		}
	}
}

func TestOperationalErrorTypeIsAlwaysLoggable(t *testing.T) {
	cases := map[string]error{
		"NonErrorThrown":             nil,
		"Error":                      errors.New("connect ECONNREFUSED 10.0.0.1:8080"),
		"ProtocolError":              fmt.Errorf("wrapped: %w", Refuse(CodeClaimsInvalid, "x")),
		"SpacePolicyValidationError": &PolicyError{Message: "x"},
		"ResolverTemplateError":      &TemplateError{Message: "x"},
		"EdgeConfigValidationError":  &EdgeConfigError{Message: "x"},
		"TimeoutError":               fmt.Errorf("call: %w", os.ErrDeadlineExceeded),
		"SpaceRegistryError":         namedError("SpaceRegistryError"),
	}
	for want, err := range cases {
		got := OperationalErrorType(err)
		if got != want {
			t.Errorf("OperationalErrorType(%v) = %q, want %q", err, got, want)
		}
		if clean := (Event{Event: "control.service.failed", ErrorType: got}).Sanitize(); clean.ErrorType != got {
			t.Errorf("%q does not survive sanitizing", got)
		}
	}

	if got := OperationalErrorType(namedError("not a class name")); got != "Error" {
		t.Errorf("a malformed class name is logged as %q", got)
	}
}

type namedError string

func (name namedError) Error() string     { return "detail that must not be logged" }
func (name namedError) ErrorType() string { return string(name) }
