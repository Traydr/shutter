package protocol

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"
)

// portFixtures is testdata/executor-port.json, generated from the TypeScript
// protocol by packages/testkit. Its expected values are TypeScript's answers.
type portFixtures struct {
	Wake struct {
		Route   string            `json:"route"`
		Replies map[string]string `json:"replies"`
	} `json:"wake"`
	Fingerprints []struct {
		SpaceID     string `json:"spaceId"`
		SourceID    string `json:"sourceId"`
		Fingerprint string `json:"fingerprint"`
	} `json:"fingerprints"`
	PathPrefixes [][2]string `json:"pathPrefixes"`
	Locators     []struct {
		Locator string        `json:"locator"`
		Rules   []fixtureRule `json:"rules"`
		Allowed bool          `json:"allowed"`
		Target  *string       `json:"target"`
		Port    string        `json:"port"`
	} `json:"locators"`
	Claims []struct {
		Name  string `json:"name"`
		Body  string `json:"body"`
		Claim *struct {
			SpaceID              string        `json:"spaceId"`
			SourceID             string        `json:"sourceId"`
			Kind                 string        `json:"kind"`
			Locator              string        `json:"locator"`
			OutputKey            string        `json:"outputKey"`
			ProcessingToken      string        `json:"processingToken"`
			ExecutionCycle       int64         `json:"executionCycle"`
			AttemptNumber        int64         `json:"attemptNumber"`
			AllowedSourceOrigins []fixtureRule `json:"allowedSourceOrigins"`
		} `json:"claim"`
		Port string `json:"port"`
	} `json:"claims"`
	Events []struct {
		Input     json.RawMessage `json:"input"`
		Sanitized map[string]any  `json:"sanitized"`
	} `json:"events"`
}

type fixtureRule struct {
	Origin     string `json:"origin"`
	PathPrefix string `json:"pathPrefix"`
}

func rules(fixtures []fixtureRule) []SourceOriginRule {
	converted := make([]SourceOriginRule, 0, len(fixtures))
	for _, rule := range fixtures {
		converted = append(converted, SourceOriginRule(rule))
	}

	return converted
}

func loadFixtures(t *testing.T) portFixtures {
	t.Helper()
	data, err := os.ReadFile("testdata/executor-port.json")
	if err != nil {
		t.Fatal(err)
	}

	var fixtures portFixtures
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	if len(fixtures.Locators) == 0 || len(fixtures.Claims) == 0 || len(fixtures.Events) == 0 {
		t.Fatal("fixtures are empty")
	}

	return fixtures
}

func TestWakeContract(t *testing.T) {
	fixtures := loadFixtures(t)
	if fixtures.Wake.Route != WakeRoute {
		t.Errorf("wake route = %q, fixture says %q", WakeRoute, fixtures.Wake.Route)
	}
	for _, result := range []InvocationResult{ResultProcessed, ResultIdle} {
		if want := `{"result":"` + string(result) + `"}`; fixtures.Wake.Replies[string(result)] != want {
			t.Errorf("reply for %s = %q, want %q", result, fixtures.Wake.Replies[string(result)], want)
		}
	}
}

func TestSourceFingerprintMatchesTypeScript(t *testing.T) {
	for _, vector := range loadFixtures(t).Fingerprints {
		if got := SourceFingerprint(vector.SpaceID, vector.SourceID); got != vector.Fingerprint {
			t.Errorf("fingerprint(%q, %q) = %q, want %q", vector.SpaceID, vector.SourceID, got, vector.Fingerprint)
		}
	}
}

func TestPathPrefixNormalizationMatchesTypeScript(t *testing.T) {
	for _, vector := range loadFixtures(t).PathPrefixes {
		if got := NormalizeSourceOriginPathPrefix(vector[0]); got != vector[1] {
			t.Errorf("normalize(%q) = %q, want %q", vector[0], got, vector[1])
		}
	}
}

func TestSourceLocatorAllowlistMatchesTypeScript(t *testing.T) {
	for _, vector := range loadFixtures(t).Locators {
		target, err := ValidateSourceLocator(vector.Locator, rules(vector.Rules))
		if vector.Port == "stricter" {
			// TypeScript allows these; this port refuses what it cannot be sure to read the same way.
			if !vector.Allowed {
				t.Errorf("%q is listed as stricter but TypeScript refuses it too", vector.Locator)
			}
			if err == nil {
				t.Errorf("%q: allowed, want refused", vector.Locator)
			}

			continue
		}

		if (err == nil) != vector.Allowed {
			t.Errorf("%q: allowed = %v, TypeScript says %v", vector.Locator, err == nil, vector.Allowed)

			continue
		}
		if err != nil {
			continue
		}

		got := "https://" + target.Host + target.EscapedPath()
		if target.RawQuery != "" {
			got += "?" + target.RawQuery
		}
		if got != *vector.Target {
			t.Errorf("%q: requests %q, TypeScript requests %q", vector.Locator, got, *vector.Target)
		}
	}
}

func TestExecutorClaimParsingMatchesTypeScript(t *testing.T) {
	for _, vector := range loadFixtures(t).Claims {
		claim, err := ParseExecutorClaim([]byte(vector.Body))
		if vector.Claim == nil {
			if err == nil {
				t.Errorf("%s: parsed, want refused", vector.Name)
			}

			continue
		}
		if err != nil {
			t.Errorf("%s: %v", vector.Name, err)

			continue
		}

		want := ExecutorClaim{
			SpaceID:              vector.Claim.SpaceID,
			SourceID:             vector.Claim.SourceID,
			Kind:                 PreviewKind(vector.Claim.Kind),
			Locator:              vector.Claim.Locator,
			OutputKey:            vector.Claim.OutputKey,
			ProcessingToken:      vector.Claim.ProcessingToken,
			ExecutionCycle:       vector.Claim.ExecutionCycle,
			AttemptNumber:        vector.Claim.AttemptNumber,
			AllowedSourceOrigins: rules(vector.Claim.AllowedSourceOrigins),
		}
		if vector.Port == "stricter" {
			// This port drops the origins it cannot read and keeps the rest as TypeScript reads them.
			kept := claim.AllowedSourceOrigins
			if len(kept) >= len(want.AllowedSourceOrigins) {
				t.Errorf("%s: is listed as stricter but kept all of %+v", vector.Name, kept)
			}
			for _, rule := range kept {
				if !slices.Contains(want.AllowedSourceOrigins, rule) {
					t.Errorf("%s: kept %+v, which TypeScript does not allow", vector.Name, rule)
				}
			}
			if _, err := ValidateSourceLocator(claim.Locator, kept); len(kept) == 0 && err == nil {
				t.Errorf("%s: a claim with no readable origin allowed its locator", vector.Name)
			}
			claim.AllowedSourceOrigins, want.AllowedSourceOrigins = nil, nil
		}
		if !reflect.DeepEqual(claim, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", vector.Name, claim, want)
		}
	}
}

func TestEventSanitizingMatchesTypeScript(t *testing.T) {
	for _, vector := range loadFixtures(t).Events {
		var event Event
		if err := json.Unmarshal(vector.Input, &event); err != nil {
			t.Fatalf("%s: %v", vector.Input, err)
		}

		encoded, err := json.Marshal(event.Sanitize())
		if err != nil {
			t.Fatal(err)
		}

		var got map[string]any
		if err := json.Unmarshal(encoded, &got); err != nil {
			t.Fatal(err)
		}
		delete(got, "level")
		if !reflect.DeepEqual(got, vector.Sanitized) {
			t.Errorf("%s:\n got %v\nwant %v", vector.Input, got, vector.Sanitized)
		}
	}
}

func TestResolveRedirect(t *testing.T) {
	allowed := []SourceOriginRule{
		{Origin: "https://uploads.example.com", PathPrefix: "/files"},
		{Origin: "https://cdn.example.com"},
	}
	current, err := ValidateSourceLocator("https://uploads.example.com/files/a/video.mp4?sig=1", allowed)
	if err != nil {
		t.Fatal(err)
	}

	for location, want := range map[string]string{
		"https://cdn.example.com/v.mp4":   "https://cdn.example.com/v.mp4",
		"//cdn.example.com/v.mp4":         "https://cdn.example.com/v.mp4",
		"/files/other.mp4":                "https://uploads.example.com/files/other.mp4",
		"other.mp4?sig=2":                 "https://uploads.example.com/files/a/other.mp4?sig=2",
		"../b.mp4":                        "https://uploads.example.com/files/b.mp4",
		"/secret.mp4":                     "",
		"../../secret.mp4":                "",
		"https://evil.example.com/v.mp4":  "",
		"http://cdn.example.com/v.mp4":    "",
		"https://cdn.example.com/v.mp4#t": "",
		`\\evil.example.com\v.mp4`:        "",
		"/files/a b.mp4":                  "",
		"/files/ü.mp4":                    "",
		"///cdn.example.com/v.mp4":        "",
		"////cdn.example.com/v.mp4":       "",
		"https:v.mp4":                     "",
	} {
		next, err := ResolveRedirect(current, location, allowed)
		got := ""
		if err == nil {
			got = next.String()
		}
		if got != want {
			t.Errorf("redirect to %q resolved to %q, want %q", location, got, want)
		}
	}
}
