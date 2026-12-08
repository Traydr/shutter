package app

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"shutter/internal/clock"
	"shutter/internal/database/dbtest"
	"shutter/internal/protocol"
	"shutter/internal/registry"
)

const (
	edgeConfigPath  = "/internal/v1/edge/config"
	edgeRefreshPath = "/internal/v1/edge/config/refresh"
)

var requestIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func examplePolicy(id string, routeClass protocol.RouteClass) protocol.SpacePolicy {
	return protocol.SpacePolicy{
		ID:                   id,
		RouteClass:           routeClass,
		Qualities:            []int{75},
		DefaultQuality:       75,
		AllowedSourceOrigins: []protocol.SourceOriginRule{{Origin: "https://sources.example.com"}},
		Resolvers:            []protocol.Resolver{},
	}
}

func createSpace(t *testing.T, runtime *Runtime, policy protocol.SpacePolicy) {
	t.Helper()

	if _, err := runtime.Registry.CreateSpace(context.Background(), policy, nil); err != nil {
		t.Fatalf("create Space %s: %v", policy.ID, err)
	}
}

func decode(t *testing.T, body string) map[string]any {
	t.Helper()

	var document map[string]any
	if err := json.Unmarshal([]byte(body), &document); err != nil {
		t.Fatalf("the body is not a JSON object: %v", err)
	}

	return document
}

func expectNoStore(t *testing.T, response answer) {
	t.Helper()

	if response.header.Get("Cache-Control") != "private, no-store" {
		t.Errorf("cache-control %q", response.header.Get("Cache-Control"))
	}
}

func TestJobRoutesAnswerUnavailableWhenPostgresIsNotConfigured(t *testing.T) {
	logger := &recordingLogger{}
	handler := build(t, without("DATABASE_URL"), Dependencies{Logger: logger}).Handler()

	for _, call := range []exchange{
		{path: "/v1/spaces/example-private/sources/source/previews/video"},
		{method: http.MethodPut, path: "/v1/spaces/example-private/sources/source/previews/video"},
		{method: http.MethodPost, path: "/v1/spaces/example-private/sources/source/purge"},
		{method: http.MethodPost, path: "/internal/v1/executors/video/claim"},
		{method: http.MethodPost, path: "/internal/v1/executors/video/jobs/example-private/source/heartbeat"},
		{method: http.MethodPost, path: "/internal/v1/executors/video/jobs/example-private/source/complete"},
		{method: http.MethodPost, path: "/internal/v1/executors/video/jobs/example-private/source/fail"},
	} {
		response := send(t, handler, call)
		if response.status != http.StatusServiceUnavailable || response.body != `{"error":{"code":"service_unavailable"}}` {
			t.Errorf("%s %s: %d %s", call.method, call.path, response.status, response.body)
		}
		expectNoStore(t, response)
	}

	for _, call := range []exchange{
		{path: "/v2/spaces/example-public/sources/media%2Fx/previews/video"},
		{method: http.MethodPost, path: "/v2/spaces/example-public/sources/media%2Fx/purge"},
	} {
		response := send(t, handler, call)
		if response.status != http.StatusServiceUnavailable || response.header.Get("Content-Type") != "application/problem+json" {
			t.Fatalf("%s: %d %s", call.path, response.status, response.header.Get("Content-Type"))
		}
		problem := decode(t, response.body)
		if problem["code"] != "service_unavailable" || problem["requestId"] != response.header.Get("X-Request-Id") {
			t.Errorf("%s: problem %v", call.path, problem)
		}
	}

	// The fallbacks are logged under their route templates, like the routes they stand in for.
	routes := map[string]bool{}
	for _, completed := range logger.named("control.http.completed") {
		routes[completed.event.HTTPRoute] = true
	}
	for _, route := range append(append([]string{}, jobRoutes...), jobRoutesV2...) {
		if !routes[route] {
			t.Errorf("no completion event names %s", route)
		}
	}
}

func TestHealthzAnswersWithEveryFeatureOff(t *testing.T) {
	logger := &recordingLogger{}
	handler := build(t, map[string]string{}, Dependencies{Logger: logger}).Handler()

	response := send(t, handler, exchange{path: "/healthz"})
	if response.status != http.StatusOK || response.body != `{"ok":true,"service":"control"}` {
		t.Fatalf("healthz: %d %s", response.status, response.body)
	}
	if len(logger.all()) != 0 {
		t.Errorf("the health check was logged: %+v", logger.all())
	}

	for _, path := range []string{"/favicon.svg", "/favicon.ico"} {
		if favicon := send(t, handler, exchange{path: path}); favicon.status != http.StatusOK || favicon.body == "" {
			t.Errorf("%s: %d", path, favicon.status)
		}
	}

	// Without a registry the Edge still gets an answer it can retry on.
	unconfigured := send(t, handler, exchange{path: edgeConfigPath, headers: bearer(token)})
	if unconfigured.status != http.StatusUnauthorized {
		t.Errorf("an Edge config read without a configured token: %d", unconfigured.status)
	}
}

func TestEdgeConfigAnswersUnavailableWithoutARegistry(t *testing.T) {
	runtime := build(t, without("DATABASE_URL"), Dependencies{})

	response := send(t, runtime.Handler(), exchange{
		path:    edgeConfigPath,
		headers: map[string]string{"Authorization": "Bearer " + token, protocol.EdgeServingGenerationHeader: "7"},
	})
	if response.status != http.StatusServiceUnavailable || response.body != `{"error":{"code":"service_unavailable"}}` {
		t.Fatalf("%d %s", response.status, response.body)
	}
	expectNoStore(t, response)
	// The read still named the generation the Edge serves.
	if latest, reported := runtime.EdgeRefresh.Latest(); !reported || latest.Generation != 7 {
		t.Errorf("latest report %+v (%v)", latest, reported)
	}
}

func TestRequestIDsAreServerGenerated(t *testing.T) {
	handler := build(t, fullEnvironment, Dependencies{}).Handler()

	response := send(t, handler, exchange{path: edgeConfigPath, headers: map[string]string{"X-Request-Id": "caller-controlled-secret"}})
	if response.status != http.StatusUnauthorized {
		t.Fatalf("status %d", response.status)
	}
	if id := response.header.Get("X-Request-Id"); !requestIDPattern.MatchString(id) {
		t.Errorf("request ID %q", id)
	}
}

func TestEdgeConfigServesOneAuthenticatedNonCacheableSnapshot(t *testing.T) {
	instant := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	runtime := build(t, fullEnvironment, Dependencies{Pool: dbtest.New(t), Now: clock.Fixed(instant)})
	createSpace(t, runtime, examplePolicy("example-private", protocol.RoutePrivate))

	key := make([]byte, 32)
	for index := range key {
		key[index] = byte(index)
	}
	added, err := runtime.Registry.AddCapabilityKey(context.Background(), "example-private", "test-key", key)
	if err != nil {
		t.Fatal(err)
	}

	handler := runtime.Handler()
	unauthenticated := send(t, handler, exchange{path: edgeConfigPath})
	if unauthenticated.status != http.StatusUnauthorized || unauthenticated.body != `{"error":{"code":"unauthorized"}}` ||
		unauthenticated.header.Get("Www-Authenticate") != "Bearer" {
		t.Fatalf("unauthenticated read: %d %s", unauthenticated.status, unauthenticated.body)
	}
	expectNoStore(t, unauthenticated)
	if wrong := send(t, handler, exchange{path: edgeConfigPath, headers: bearer(strings.Repeat("x", 40))}); wrong.status != http.StatusUnauthorized {
		t.Fatalf("a wrong token read the snapshot: %d", wrong.status)
	}

	response := send(t, handler, exchange{path: edgeConfigPath, headers: bearer(token)})
	if response.status != http.StatusOK || response.header.Get("Content-Type") != "application/json" {
		t.Fatalf("snapshot read: %d %s", response.status, response.header.Get("Content-Type"))
	}
	expectNoStore(t, response)

	want := `{"schemaVersion":"v1","generation":` + strconv.FormatInt(added.Generation, 10) +
		`,"generatedAt":"2026-08-11T12:00:00.000Z","spaces":[{"id":"example-private","qualities":[75],"defaultQuality":75,` +
		`"allowedSourceOrigins":[{"origin":"https://sources.example.com"}],"routeClass":"private","resolvers":[]}],` +
		`"capabilityKeys":{"example-private":{"test-key":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"}}}`
	if response.body != want {
		t.Errorf("snapshot\n got %s\nwant %s", response.body, want)
	}
}

func TestEdgeConfigTakesTheServingGenerationFromTheReadAndAsksForAReportOnlyWhenNeeded(t *testing.T) {
	now := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	runtime := build(t, fullEnvironment, Dependencies{Pool: dbtest.New(t), Now: func() time.Time { return now }})
	createSpace(t, runtime, examplePolicy("example-public", protocol.RoutePublic))
	generation, err := runtime.Registry.Generation(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	current := strconv.FormatInt(generation.Generation, 10)

	handler := runtime.Handler()
	read := func(serving string, credential string) string {
		headers := bearer(credential)
		if serving != "" {
			headers[protocol.EdgeServingGenerationHeader] = serving
		}

		return send(t, handler, exchange{path: edgeConfigPath, headers: headers}).header.Get(protocol.EdgeRefreshReportHeader)
	}
	expectNoReport := func(when string) {
		t.Helper()

		if latest, reported := runtime.EdgeRefresh.Latest(); reported {
			t.Fatalf("%s: a report was recorded: %+v", when, latest)
		}
	}

	// A fresh isolate names nothing, and Control has no report yet.
	if directive := read("", token); directive != "wanted" {
		t.Fatalf("first read: %q", directive)
	}
	expectNoReport("after a read that names nothing")
	// Neither an unauthenticated nor a malformed name counts.
	if directive := read(current, strings.Repeat("x", 40)); directive != "" {
		t.Fatalf("an unauthenticated read was given a directive: %q", directive)
	}
	if directive := read("0"+current, token); directive != "wanted" {
		t.Fatalf("a malformed name: %q", directive)
	}
	expectNoReport("after an unauthenticated and a malformed name")
	// An isolate serving the current generation names it: that is the report.
	if directive := read(current, token); directive != "current" {
		t.Fatalf("a read naming the current generation: %q", directive)
	}
	if latest, reported := runtime.EdgeRefresh.Latest(); !reported || latest.Generation != generation.Generation || !latest.RefreshedAt.Equal(now) {
		t.Fatalf("latest report %+v (%v)", latest, reported)
	}
	// With only fresh isolates reading, the record goes stale and Control asks again.
	now = time.Date(2026, 8, 11, 12, 4, 59, 999_000_000, time.UTC)
	if directive := read("", token); directive != "current" {
		t.Fatalf("just inside the liveness window: %q", directive)
	}
	now = time.Date(2026, 8, 11, 12, 5, 0, 0, time.UTC)
	if directive := read("", token); directive != "wanted" {
		t.Fatalf("at the end of the liveness window: %q", directive)
	}
}

func TestEdgeRefreshReportsAreRecordedForTheAdminSurface(t *testing.T) {
	instant := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	// The report needs no registry: it is recorded in memory.
	runtime := build(t, without("DATABASE_URL"), Dependencies{Now: clock.Fixed(instant)})
	handler := runtime.Handler()

	post := func(headers map[string]string, body string) answer {
		return send(t, handler, exchange{method: http.MethodPost, path: edgeRefreshPath, headers: headers, body: body})
	}

	unauthenticated := post(map[string]string{"Content-Type": "application/json"}, `{"generation":4}`)
	if unauthenticated.status != http.StatusUnauthorized || unauthenticated.header.Get("Www-Authenticate") != "Bearer" {
		t.Fatalf("unauthenticated report: %d", unauthenticated.status)
	}

	refused := map[string]answer{
		"an unknown field":        post(jsonRequest(token), `{"generation":4,"extra":true}`),
		"a negative generation":   post(jsonRequest(token), `{"generation":-1}`),
		"a body that is not JSON": post(jsonRequest(token), `{"generation":`),
		"no body":                 post(jsonRequest(token), ``),
		"another content type":    post(map[string]string{"Authorization": "Bearer " + token, "Content-Type": "text/plain"}, `{"generation":4}`),
		"no content type":         post(bearer(token), `{"generation":4}`),
	}
	for name, response := range refused {
		if response.status != http.StatusBadRequest || response.body != `{"error":{"code":"request_invalid"}}` {
			t.Errorf("%s: %d %s", name, response.status, response.body)
		}
		expectNoStore(t, response)
	}
	if _, reported := runtime.EdgeRefresh.Latest(); reported {
		t.Fatal("a refused report was recorded")
	}

	accepted := post(map[string]string{"Authorization": "Bearer " + token, "Content-Type": "Application/JSON; charset=utf-8"}, `{"generation":4}`)
	if accepted.status != http.StatusNoContent || accepted.body != "" {
		t.Fatalf("accepted report: %d %q", accepted.status, accepted.body)
	}
	expectNoStore(t, accepted)
	if latest, reported := runtime.EdgeRefresh.Latest(); !reported || latest.Generation != 4 || !latest.RefreshedAt.Equal(instant) {
		t.Errorf("latest report %+v (%v)", latest, reported)
	}

	// A wrong method is not this route.
	if wrong := send(t, handler, exchange{path: edgeRefreshPath, headers: bearer(token)}); !wrong.unregistered() {
		t.Errorf("GET on the report route: %d", wrong.status)
	}
}

// failingRegistry is a registry whose snapshot read fails or panics.
type failingRegistry struct {
	registry.Registry
	fault func() error
}

func (failing failingRegistry) LoadEdgeSnapshot(context.Context) (*registry.EdgeSnapshot, error) {
	return nil, failing.fault()
}

func TestEdgeConfigAnswersUnavailableWhenTheRegistryFails(t *testing.T) {
	logger := &recordingLogger{}
	runtime := build(t, fullEnvironment, Dependencies{Logger: logger})
	runtime.Registry = failingRegistry{fault: func() error { return context.DeadlineExceeded }}

	response := send(t, runtime.Handler(), exchange{path: edgeConfigPath, headers: bearer(token)})
	if response.status != http.StatusServiceUnavailable || response.body != `{"error":{"code":"service_unavailable"}}` {
		t.Fatalf("%d %s", response.status, response.body)
	}
	expectNoStore(t, response)
	if response.header.Get(protocol.EdgeRefreshReportHeader) != "" {
		t.Error("a failed read carried a report directive")
	}
}

func TestUncaughtFailuresStayBehindAGenericErrorBody(t *testing.T) {
	logger := &recordingLogger{}
	runtime := build(t, fullEnvironment, Dependencies{Logger: logger})
	runtime.Registry = failingRegistry{fault: func() error { panic("sentinel-secret-error-message") }}

	response := send(t, runtime.Handler(), exchange{path: edgeConfigPath, headers: bearer(token)})
	if response.status != http.StatusInternalServerError || response.body != `{"error":{"code":"internal_error"}}` {
		t.Fatalf("%d %s", response.status, response.body)
	}
	if id := response.header.Get("X-Request-Id"); !requestIDPattern.MatchString(id) {
		t.Errorf("request ID %q", id)
	}

	failures := logger.named("control.service.failed")
	if len(failures) != 1 || failures[0].event.HTTPRoute != edgeConfigPath || failures[0].event.RequestID != response.header.Get("X-Request-Id") {
		t.Fatalf("failure events %+v", failures)
	}
	for _, entry := range logger.all() {
		encoded, err := json.Marshal(entry.event)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "sentinel") {
			t.Errorf("an event repeats the failure's message: %s", encoded)
		}
	}
}
