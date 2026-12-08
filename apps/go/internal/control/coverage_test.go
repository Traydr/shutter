package control

import (
	"reflect"
	"testing"

	"shutter/internal/protocol"
)

func active(rules ...protocol.SourceOriginRule) CoverageSpace {
	return CoverageSpace{Active: true, AllowedSourceOrigins: rules}
}

func rule(origin string, pathPrefix string) protocol.SourceOriginRule {
	return protocol.SourceOriginRule{Origin: origin, PathPrefix: pathPrefix}
}

// Each expectation is deploymentCoverage's output for the same arguments.
func TestCoverageMatchesTheNodeService(t *testing.T) {
	cases := []struct {
		name       string
		spaces     []CoverageSpace
		configured string
		mediaStore string
		want       DeploymentCoverage
	}{
		{
			"covered, deduplicated, sorted, decommissioned Spaces left out",
			[]CoverageSpace{
				active(rule("https://b.example", ""), rule("https://a.example", "/media")),
				{Active: false, AllowedSourceOrigins: []protocol.SourceOriginRule{rule("https://gone.example", "")}},
				active(rule("https://a.example", "/media")),
			},
			"https://a.example/media/, https://b.example", "",
			DeploymentCoverage{DerivedValue: "https://a.example/media/,https://b.example/", Uncovered: []string{}},
		},
		{
			"a prefix covers whole segments only",
			[]CoverageSpace{active(rule("https://a.example", "/media"))},
			"https://a.example/med", "",
			DeploymentCoverage{DerivedValue: "https://a.example/media/", Uncovered: []string{"https://a.example/media"}},
		},
		{
			"a configured prefix is normalized",
			[]CoverageSpace{active(rule("https://a.example", "/media/deep"))},
			"HTTPS://A.EXAMPLE:443/media//", "",
			DeploymentCoverage{DerivedValue: "https://a.example/media/deep/", Uncovered: []string{}},
		},
		{
			"nothing configured",
			[]CoverageSpace{active(rule("https://a.example", ""))},
			"", "https://store.example/bucket/",
			DeploymentCoverage{
				DerivedValue:     "https://a.example/,https://store.example/bucket/",
				Uncovered:        []string{"https://a.example", "https://store.example/bucket"},
				MediaStoreSource: "https://store.example/bucket",
			},
		},
		{
			"unusable configured entries cover nothing",
			[]CoverageSpace{active(rule("https://a.example", ""))},
			"https://a.example/?x=1,https://store.example/bucket#f,http://a.example, ,nonsense", " https://store.example/bucket/masters/ ",
			DeploymentCoverage{
				DerivedValue:     "https://a.example/,https://store.example/bucket/masters/",
				Uncovered:        []string{"https://a.example", "https://store.example/bucket/masters"},
				MediaStoreSource: "https://store.example/bucket/masters",
			},
		},
		{
			"no Spaces and an unusable Media Store",
			nil, "https://a.example", "not a url",
			DeploymentCoverage{DerivedValue: "", Uncovered: []string{}},
		},
		{
			"dot segments and spaces",
			[]CoverageSpace{active(rule("https://a.example", "/a/b"))},
			"https://a.example/a/./c/../b/", "https://store.example:8443/x y/",
			DeploymentCoverage{
				DerivedValue:     "https://a.example/a/b/,https://store.example:8443/x%20y/",
				Uncovered:        []string{"https://store.example:8443/x%20y"},
				MediaStoreSource: "https://store.example:8443/x%20y",
			},
		},
		{
			"an empty query or fragment is none",
			[]CoverageSpace{active(rule("https://a.example", ""))},
			"https://a.example?,https://a.example#", "",
			DeploymentCoverage{DerivedValue: "https://a.example/", Uncovered: []string{}},
		},
	}

	for _, vector := range cases {
		t.Run(vector.name, func(t *testing.T) {
			coverage := Coverage(vector.spaces, vector.configured, vector.mediaStore)
			if !reflect.DeepEqual(coverage, vector.want) {
				t.Errorf("coverage %+v\nwant %+v", coverage, vector.want)
			}
		})
	}
}

func TestCoverageWireForm(t *testing.T) {
	encoded, err := EncodeJSON(Coverage([]CoverageSpace{active(rule("https://a.example", ""))}, "", "https://store.example/bucket/"))
	if err != nil {
		t.Fatal(err)
	}

	want := `{"derivedValue":"https://a.example/,https://store.example/bucket/","uncovered":["https://a.example","https://store.example/bucket"],"mediaStoreSource":"https://store.example/bucket"}`
	if string(encoded) != want {
		t.Errorf("encoded %s", encoded)
	}

	empty, err := EncodeJSON(Coverage(nil, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	if string(empty) != `{"derivedValue":"","uncovered":[]}` {
		t.Errorf("encoded %s", empty)
	}
}

func TestSourceOriginPrefix(t *testing.T) {
	for want, origin := range map[string]protocol.SourceOriginRule{
		"https://a.example":       rule("https://a.example", ""),
		"https://b.example":       rule("https://b.example", "/"),
		"https://c.example/media": rule("https://c.example", "/media/"),
	} {
		if prefix := SourceOriginPrefix(origin); prefix != want {
			t.Errorf("%+v: %q, want %q", origin, prefix, want)
		}
	}
}
