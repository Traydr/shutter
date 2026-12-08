package telemetry

import (
	"errors"
	"testing"
	"time"
)

func TestReadEnvironmentReadsEveryVariableTheLoggerUses(t *testing.T) {
	asked := []string{}
	environment := ReadEnvironment(func(name string) string {
		asked = append(asked, name)

		return "value of " + name
	})

	if len(asked) != 11 || environment.OTLPEndpoint != "value of OTEL_EXPORTER_OTLP_LOGS_ENDPOINT" ||
		environment.OTLPAllowedEndpoints != "value of OTEL_EXPORTER_OTLP_LOGS_ALLOWED_ENDPOINTS" ||
		environment.RailwayGitCommitSHA != "value of RAILWAY_GIT_COMMIT_SHA" || environment.NodeEnv != "value of NODE_ENV" {
		t.Fatalf("asked %v, read %+v", asked, environment)
	}
}

func TestReadOTLPConfigReturnsNothingWithoutAnEndpoint(t *testing.T) {
	config, err := ReadOTLPConfig(Environment{OTLPHeaders: openObserveHeaders, OTLPProtocol: "grpc"}, nil)
	if config != nil || err != nil {
		t.Fatalf("got %+v, %v", config, err)
	}
}

func TestReadOTLPConfigAcceptsOnlyAnApprovedEndpointWithTheOpenObservePair(t *testing.T) {
	const endpoint = "https://observe.example.test/api/default/v1/logs"
	valid := Environment{
		OTLPEndpoint:         endpoint,
		OTLPAllowedEndpoints: " https://other.example.test/v1/logs , " + endpoint + ",",
		OTLPHeaders:          openObserveHeaders,
		OTLPProtocol:         "http/json",
	}

	config, err := ReadOTLPConfig(valid, nil)
	if err != nil {
		t.Fatal(err)
	}
	if config.Endpoint != endpoint || config.Timeout != 5*time.Second || len(config.Headers) != 2 ||
		config.Headers[0] != (Header{Name: "Authorization", Value: "Basic dXNlcjpwYXNzd29yZA=="}) ||
		config.Headers[1] != (Header{Name: "stream-name", Value: "default"}) {
		t.Fatalf("config = %+v", config)
	}

	with := func(change func(*Environment)) Environment {
		environment := valid
		change(&environment)

		return environment
	}
	refused := map[string]Environment{
		"no allowlist":           with(func(e *Environment) { e.OTLPAllowedEndpoints = "" }),
		"blank allowlist":        with(func(e *Environment) { e.OTLPAllowedEndpoints = " , " }),
		"unapproved endpoint":    with(func(e *Environment) { e.OTLPEndpoint = "https://attacker.example.test/api/default/v1/logs" }),
		"another path":           with(func(e *Environment) { e.OTLPEndpoint = endpoint + "/extra" }),
		"an invalid approved":    with(func(e *Environment) { e.OTLPAllowedEndpoints = endpoint + ",not a url" }),
		"grpc":                   with(func(e *Environment) { e.OTLPProtocol = "grpc" }),
		"http/protobuf":          with(func(e *Environment) { e.OTLPProtocol = "http/protobuf" }),
		"credentials in the URL": with(func(e *Environment) { e.OTLPEndpoint = "https://user:pass@observe.example.test/api/default/v1/logs" }),
		"a query":                with(func(e *Environment) { e.OTLPEndpoint = endpoint + "?stream=other" }),
		"a fragment":             with(func(e *Environment) { e.OTLPEndpoint = endpoint + "#x" }),
		"not http":               with(func(e *Environment) { e.OTLPEndpoint = "file:///api/default/v1/logs" }),
		"no headers":             with(func(e *Environment) { e.OTLPHeaders = "" }),
		"blank headers":          with(func(e *Environment) { e.OTLPHeaders = "  " }),
		"only the stream":        with(func(e *Environment) { e.OTLPHeaders = "stream-name=default" }),
		"a third header":         with(func(e *Environment) { e.OTLPHeaders = openObserveHeaders + ",x-extra=1" }),
		"another stream": with(func(e *Environment) {
			e.OTLPHeaders = "Authorization=Basic%20dXNlcjpwYXNzd29yZA%3D%3D,stream-name=other"
		}),
		"bearer authorization":     with(func(e *Environment) { e.OTLPHeaders = "Authorization=Bearer%20token,stream-name=default" }),
		"a repeated header":        with(func(e *Environment) { e.OTLPHeaders = "stream-name=default,Stream-Name=default" }),
		"an entry without a name":  with(func(e *Environment) { e.OTLPHeaders = "=Basic%20dXNlcg%3D%3D,stream-name=default" }),
		"an entry without a value": with(func(e *Environment) { e.OTLPHeaders = "Authorization,stream-name=default" }),
		"a malformed escape":       with(func(e *Environment) { e.OTLPHeaders = "Authorization=Basic%2,stream-name=default" }),
		"an escape that is not UTF-8": with(func(e *Environment) {
			e.OTLPHeaders = "Authorization=Basic%20dXNlcg%3D%3D,stream-name=default%FF"
		}),
		"a line break in a value": with(func(e *Environment) {
			e.OTLPHeaders = "Authorization=Basic%20dXNlcg%3D%3D%0D%0AX-Injected%3A1,stream-name=default"
		}),
		"a name that is no token": with(func(e *Environment) { e.OTLPHeaders = "Author%20ization=Basic%20dXNlcg%3D%3D,stream-name=default" }),
		"timeout zero":            with(func(e *Environment) { e.OTLPTimeout = "0" }),
		"timeout with a fraction": with(func(e *Environment) { e.OTLPTimeout = "1.5" }),
		"timeout with a unit":     with(func(e *Environment) { e.OTLPTimeout = "5s" }),
		"timeout beyond a number": with(func(e *Environment) { e.OTLPTimeout = "99999999999999999999" }),
	}
	for name, environment := range refused {
		if config, err := ReadOTLPConfig(environment, nil); !errors.Is(err, ErrOTLPConfig) || config != nil {
			t.Errorf("%s: got %+v, %v", name, config, err)
		}
	}
}

func TestReadOTLPConfigComparesEndpointsAsURLsAndCapsTheTimeout(t *testing.T) {
	environment := Environment{
		OTLPEndpoint: "HTTPS://Observe.Example.Test:443/api/default/v1/logs",
		OTLPHeaders:  "stream-name = default , authorization = Basic%20dXNlcjpwYXNzd29yZA%3D%3D",
		OTLPTimeout:  "250",
	}

	config, err := ReadOTLPConfig(environment, []string{"https://observe.example.test/api/default/v1/logs"})
	if err != nil {
		t.Fatal(err)
	}
	if config.Endpoint != "https://observe.example.test/api/default/v1/logs" || config.Timeout != 250*time.Millisecond {
		t.Fatalf("config = %+v", config)
	}

	environment.OTLPTimeout = "60000"
	capped, err := ReadOTLPConfig(environment, []string{"https://observe.example.test/api/default/v1/logs"})
	if err != nil || capped.Timeout != MaxExportTimeout {
		t.Fatalf("config = %+v, %v", capped, err)
	}

	// An explicit allowlist replaces the environment's, even an empty one.
	environment.OTLPAllowedEndpoints = "https://observe.example.test/api/default/v1/logs"
	if _, err := ReadOTLPConfig(environment, []string{}); !errors.Is(err, ErrOTLPConfig) {
		t.Fatalf("an empty explicit allowlist approved the endpoint: %v", err)
	}

	origin := Environment{OTLPEndpoint: "http://127.0.0.1:4318", OTLPHeaders: openObserveHeaders}
	local, err := ReadOTLPConfig(origin, []string{"http://127.0.0.1:4318/"})
	if err != nil || local.Endpoint != "http://127.0.0.1:4318/" {
		t.Fatalf("config = %+v, %v", local, err)
	}
}
