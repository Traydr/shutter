package adminapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"shutter/internal/addressguard"
	"shutter/internal/clock"
	"shutter/internal/control"
	"shutter/internal/control/adminapi"
	"shutter/internal/database/dbtest"
	"shutter/internal/protocol"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
	"shutter/internal/schema"
	"shutter/internal/telemetry"
)

const token = "admin_api_token_abcdefghijklmnopqrstuvwxyz0123"

var fixedNow = time.Date(2026, 9, 12, 10, 0, 0, 0, time.UTC)

// publicSpace is the Space most tests start with.
const publicSpace = `{
	"id": "example-public",
	"routeClass": "public",
	"qualities": [60, 75],
	"defaultQuality": 75,
	"allowedSourceOrigins": [
		{"origin": "https://uploads.example.test"},
		{"origin": "https://objects.example.test", "pathPrefix": "/example-bucket"}
	],
	"resolvers": []
}`

// recordingLogger keeps every event, as the service's logger would receive it.
type recordingLogger struct {
	mutex  sync.Mutex
	events []protocol.Event
}

func (logger *recordingLogger) Emit(level telemetry.Level, event protocol.Event) {
	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	event.Level = string(level)
	logger.events = append(logger.events, event)
}

func (logger *recordingLogger) Shutdown(context.Context) error { return nil }

func (logger *recordingLogger) named(name string) []protocol.Event {
	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	matching := []protocol.Event{}
	for _, event := range logger.events {
		if event.Event == name {
			matching = append(matching, event)
		}
	}

	return matching
}

// newRegistry opens a Space Registry on its own migrated database, holding the
// Spaces whose policy documents are given.
func newRegistry(t *testing.T, spaces ...string) *registry.Postgres {
	t.Helper()

	pool := dbtest.New(t)
	stored, err := registry.NewPostgres(pool, registry.Options{
		EncryptionKey: bytes.Repeat([]byte{7}, 32),
		Clock:         clock.Fixed(fixedNow),
	})
	if err != nil {
		t.Fatalf("open the registry: %v", err)
	}
	// Registered after the pool's close, so it runs first.
	t.Cleanup(stored.Wait)

	for _, document := range spaces {
		value, err := schema.Decode([]byte(document))
		if err != nil {
			t.Fatalf("decode a seed policy: %v", err)
		}
		policy, err := protocol.ParseSpacePolicy(value)
		if err != nil {
			t.Fatalf("parse a seed policy: %v", err)
		}
		if _, err := stored.CreateSpace(context.Background(), policy, nil); err != nil {
			t.Fatalf("seed a Space: %v", err)
		}
	}

	return stored
}

// defaults is the runtime most tests use, over the given registry.
func defaults(stored registry.Registry) adminapi.Runtime {
	return adminapi.Runtime{
		Token:                  func() string { return token },
		Registry:               stored,
		Now:                    clock.Fixed(fixedNow),
		ImgproxyAllowedSources: func() string { return "https://uploads.example.test/" },
		MediaStoreSource:       func() string { return "" },
		EdgeBaseURL:            func() string { return "https://edge.example.test" },
	}
}

// service is the admin API behind Control's router, as a test calls it.
type service struct {
	t      *testing.T
	router *control.Router
	logger *recordingLogger
	// token is the bearer token calls carry; "" sends none.
	token string
}

func serve(t *testing.T, runtime adminapi.Runtime) *service {
	t.Helper()

	logger := &recordingLogger{}
	router := control.NewRouter(logger)
	adminapi.Register(router, runtime)

	return &service{t: t, router: router, logger: logger, token: token}
}

// answer is one response, with its body decoded when it is JSON.
type answer struct {
	status int
	header http.Header
	raw    string
	body   map[string]any
}

// send makes one request. A nil document sends no body.
func (api *service) send(method string, path string, contentType string, body []byte) answer {
	api.t.Helper()

	var request *http.Request
	if body == nil {
		request = httptest.NewRequest(method, path, nil)
	} else {
		request = httptest.NewRequest(method, path, bytes.NewReader(body))
		request.Header.Set("Content-Type", contentType)
	}
	if api.token != "" {
		request.Header.Set("Authorization", "Bearer "+api.token)
	}

	recorder := httptest.NewRecorder()
	api.router.ServeHTTP(recorder, request)

	response := answer{status: recorder.Code, header: recorder.Header(), raw: recorder.Body.String()}
	if strings.Contains(recorder.Header().Get("Content-Type"), "json") && recorder.Body.Len() > 0 {
		if err := json.Unmarshal(recorder.Body.Bytes(), &response.body); err != nil {
			api.t.Fatalf("%s %s answered a body that is not JSON: %v", method, path, err)
		}
	}
	if recorder.Header().Get("X-Request-Id") == "" {
		api.t.Fatalf("%s %s answered without a request ID", method, path)
	}

	return response
}

func (api *service) get(path string) answer {
	api.t.Helper()

	return api.send(http.MethodGet, path, "", nil)
}

// call sends a JSON document; an empty document sends no body.
func (api *service) call(method string, path string, document string) answer {
	api.t.Helper()

	if document == "" {
		return api.send(method, path, "", nil)
	}

	return api.send(method, path, "application/json", []byte(document))
}

// expect fails unless the answer has the status, and returns the answer.
func (response answer) expect(t *testing.T, status int) answer {
	t.Helper()

	if response.status != status {
		t.Fatalf("status %d, want %d; body %s", response.status, status, response.raw)
	}
	if got := response.header.Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("cache-control %q on a %d", got, status)
	}

	return response
}

// expectProblem fails unless the answer is the problem with the code.
func (response answer) expectProblem(t *testing.T, status int, code string) answer {
	t.Helper()

	response.expect(t, status)
	if got := response.header.Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("content-type %q on a problem", got)
	}
	if response.body["code"] != code {
		t.Fatalf("problem code %v, want %s", response.body["code"], code)
	}
	if response.body["type"] != "https://shutter.traydr.dev/problems/"+code {
		t.Fatalf("problem type %v", response.body["type"])
	}
	if response.body["requestId"] != response.header.Get("X-Request-Id") {
		t.Fatalf("problem requestId %v does not name the request", response.body["requestId"])
	}

	return response
}

// at reads a nested member of a decoded body, such as at(body, "space", "policy", "id").
func at(t *testing.T, document any, path ...string) any {
	t.Helper()

	current := document
	for _, key := range path {
		object, isObject := current.(map[string]any)
		if !isObject {
			t.Fatalf("no member %q on the path %v", key, path)
		}
		current = object[key]
	}

	return current
}

func list(t *testing.T, value any) []any {
	t.Helper()

	items, isList := value.([]any)
	if !isList {
		t.Fatalf("%v is not a list", value)
	}

	return items
}

func text(t *testing.T, value any) string {
	t.Helper()

	string, isString := value.(string)
	if !isString {
		t.Fatalf("%v is not a string", value)
	}

	return string
}

func TestRefusesEveryRouteWithoutTheTokenAndReportsAnAbsentRegistry(t *testing.T) {
	stored := newRegistry(t, publicSpace)

	anonymous := serve(t, defaults(stored))
	anonymous.token = ""
	refused := anonymous.get("/v1/admin/overview").expectProblem(t, http.StatusUnauthorized, "unauthorized")
	if got := refused.header.Get("Www-Authenticate"); got != "Bearer" {
		t.Fatalf("www-authenticate %q", got)
	}
	if refused.body["title"] != "Unauthorized" || refused.body["status"] != float64(401) {
		t.Fatalf("problem %v", refused.body)
	}

	wrong := serve(t, defaults(stored))
	wrong.token = strings.Repeat("x", 40)
	wrong.get("/v1/admin/overview").expectProblem(t, http.StatusUnauthorized, "unauthorized")

	// The scheme is matched exactly, and a short configured token opens nothing.
	lowercase := httptest.NewRequest(http.MethodGet, "/v1/admin/overview", nil)
	lowercase.Header.Set("Authorization", "bearer "+token)
	recorder := httptest.NewRecorder()
	serve(t, defaults(stored)).router.ServeHTTP(recorder, lowercase)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("a lowercase scheme answered %d", recorder.Code)
	}

	short := defaults(stored)
	short.Token = func() string { return "short" }
	shortService := serve(t, short)
	shortService.token = "short"
	shortService.get("/v1/admin/overview").expectProblem(t, http.StatusUnauthorized, "unauthorized")

	unset := defaults(nil)
	unset.Token = nil
	serve(t, unset).get("/v1/admin/overview").expectProblem(t, http.StatusUnauthorized, "unauthorized")

	noRegistry := defaults(nil)
	unavailable := serve(t, noRegistry).get("/v1/admin/overview").expectProblem(t, http.StatusServiceUnavailable, "service_unavailable")
	if _, hasDetail := unavailable.body["detail"]; hasDetail {
		t.Fatalf("an absent registry was explained: %v", unavailable.body)
	}
}

func TestAnswersAnUnknownAdminPathWithAProblem(t *testing.T) {
	api := serve(t, defaults(newRegistry(t, publicSpace)))

	for _, path := range []string{"/v1/admin/nothing", "/v1/admin", "/v1/admin/", "/v1/admin/overview/"} {
		api.get(path).expectProblem(t, http.StatusNotFound, "not_found")
	}
	// A known path with a method no route serves is not found either, never 405.
	api.call(http.MethodPost, "/v1/admin/overview", "").expectProblem(t, http.StatusNotFound, "not_found")
	api.call(http.MethodDelete, "/v1/admin/spaces/example-public", "").expectProblem(t, http.StatusNotFound, "not_found")

	events := api.logger.named("control.http.completed")
	if len(events) != 6 {
		t.Fatalf("%d completion events", len(events))
	}
	if events[0].HTTPRoute != protocol.UnmatchedRoute || events[0].HTTPStatusCode != http.StatusNotFound {
		t.Fatalf("event %+v", events[0])
	}
}

func TestGuardsRunBeforeTheBodyLimitAndTheLimitCoversUnknownPaths(t *testing.T) {
	stored := newRegistry(t)
	huge := `{"id":"` + strings.Repeat("x", 40_000) + `"}`

	api := serve(t, defaults(stored))
	api.call(http.MethodPost, "/v1/admin/spaces", huge).expectProblem(t, http.StatusRequestEntityTooLarge, "payload_too_large")
	api.call(http.MethodPost, "/v1/admin/nothing", huge).expectProblem(t, http.StatusRequestEntityTooLarge, "payload_too_large")

	// A body exactly at the limit is read; one byte more is not.
	atLimit := `{"id":"` + strings.Repeat("x", 32*1024-9) + `"}`
	if len(atLimit) != 32*1024 {
		t.Fatalf("the limit body is %d bytes", len(atLimit))
	}
	api.call(http.MethodPost, "/v1/admin/spaces", atLimit).expectProblem(t, http.StatusBadRequest, "request_invalid")
	api.call(http.MethodPost, "/v1/admin/spaces", atLimit+" ").expectProblem(t, http.StatusRequestEntityTooLarge, "payload_too_large")

	anonymous := serve(t, defaults(stored))
	anonymous.token = ""
	anonymous.call(http.MethodPost, "/v1/admin/spaces", huge).expectProblem(t, http.StatusUnauthorized, "unauthorized")

	serve(t, defaults(nil)).call(http.MethodPost, "/v1/admin/spaces", huge).expectProblem(t, http.StatusServiceUnavailable, "service_unavailable")
}

func TestReportsTheRegistryStateAndDeploymentCoverageOnTheOverview(t *testing.T) {
	stored := newRegistry(t, publicSpace)
	refresh := control.NewEdgeRefreshTracker(clock.Fixed(fixedNow))
	refresh.Report(0)

	runtime := defaults(stored)
	runtime.EdgeRefresh = refresh
	api := serve(t, runtime)

	overview := api.get("/v1/admin/overview").expect(t, http.StatusOK)
	if got := overview.header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("content-type %q", got)
	}

	// Creating the seed Space was the registry's first write.
	const want = `{"generation":1,"registryUpdatedAt":"2026-09-12T10:00:00.000Z","spaces":[{"policy":{"id":"example-public","qualities":[60,75],"defaultQuality":75,"allowedSourceOrigins":[{"origin":"https://uploads.example.test"},{"origin":"https://objects.example.test","pathPrefix":"/example-bucket"}],"routeClass":"public","resolvers":[]},"status":"active","createdAt":"2026-09-12T10:00:00.000Z","updatedAt":"2026-09-12T10:00:00.000Z"}],"coverage":{"derivedValue":"https://objects.example.test/example-bucket/,https://uploads.example.test/","uncovered":["https://objects.example.test/example-bucket"]},"edgeRefresh":{"generation":0,"refreshedAt":"2026-09-12T10:00:00.000Z"},"edgeBaseUrl":"https://edge.example.test"}`
	if overview.raw != want {
		t.Fatalf("overview\n got %s\nwant %s", overview.raw, want)
	}

	// HEAD is served as GET, without the body.
	head := api.send(http.MethodHead, "/v1/admin/overview", "", nil).expect(t, http.StatusOK)
	if head.raw != "" {
		t.Fatalf("HEAD answered a body: %s", head.raw)
	}

	// Without an Edge report or a named Edge, both members are left out.
	bare := defaults(stored)
	bare.EdgeBaseURL = nil
	bare.EdgeRefresh = control.NewEdgeRefreshTracker(clock.Fixed(fixedNow))
	plain := serve(t, bare).get("/v1/admin/overview").expect(t, http.StatusOK)
	for _, member := range []string{"edgeRefresh", "edgeBaseUrl"} {
		if _, present := plain.body[member]; present {
			t.Fatalf("an unconfigured %s was reported", member)
		}
	}

	events := api.logger.named("control.http.completed")
	if len(events) != 2 || events[0].HTTPRoute != protocol.RouteAdminOverview || events[0].HTTPMethod != http.MethodGet {
		t.Fatalf("events %+v", events)
	}
}

func TestCountsTheMediaStorePrefixInTheOverviewAllowlistNotInASpaces(t *testing.T) {
	stored := newRegistry(t, publicSpace)
	const mediaStoreSource = "https://account.r2.example.test/shutter-media"

	missing := defaults(stored)
	missing.MediaStoreSource = func() string { return mediaStoreSource }
	api := serve(t, missing)

	coverage := at(t, api.get("/v1/admin/overview").expect(t, http.StatusOK).body, "coverage")
	if at(t, coverage, "mediaStoreSource") != mediaStoreSource {
		t.Fatalf("coverage %v", coverage)
	}
	if !strings.Contains(","+text(t, at(t, coverage, "derivedValue"))+",", ","+mediaStoreSource+"/,") {
		t.Fatalf("the derived value leaves out the Media Store: %v", coverage)
	}
	if !containsText(t, at(t, coverage, "uncovered"), mediaStoreSource) {
		t.Fatalf("the Media Store is not reported uncovered: %v", coverage)
	}

	detail := api.get("/v1/admin/spaces/example-public").expect(t, http.StatusOK)
	if _, present := at(t, detail.body, "coverage").(map[string]any)["mediaStoreSource"]; present {
		t.Fatalf("a Space's coverage counts the Media Store: %s", detail.raw)
	}

	covered := defaults(stored)
	covered.MediaStoreSource = func() string { return mediaStoreSource }
	covered.ImgproxyAllowedSources = func() string { return "https://uploads.example.test/," + mediaStoreSource + "/" }
	uncovered := at(t, serve(t, covered).get("/v1/admin/overview").expect(t, http.StatusOK).body, "coverage", "uncovered")
	if containsText(t, uncovered, mediaStoreSource) {
		t.Fatalf("a covered Media Store is reported uncovered: %v", uncovered)
	}
}

func containsText(t *testing.T, items any, wanted string) bool {
	t.Helper()

	for _, item := range list(t, items) {
		if item == wanted {
			return true
		}
	}

	return false
}

func TestWalksASpaceThroughItsLife(t *testing.T) {
	stored := newRegistry(t)
	api := serve(t, defaults(stored))

	created := api.call(http.MethodPost, "/v1/admin/spaces", `{
		"id": "ernesta",
		"routeClass": "private",
		"qualities": [60, 80],
		"defaultQuality": 80,
		"allowedSourceOrigins": [{"origin": "https://uploads.example.test", "pathPrefix": "/f/"}]
	}`).expect(t, http.StatusCreated)
	const wantCreated = `{"generation":1,"space":{"policy":{"id":"ernesta","qualities":[60,80],"defaultQuality":80,"allowedSourceOrigins":[{"origin":"https://uploads.example.test","pathPrefix":"/f"}],"routeClass":"private","resolvers":[]},"status":"active","createdAt":"2026-09-12T10:00:00.000Z","updatedAt":"2026-09-12T10:00:00.000Z"}}`
	if created.raw != wantCreated {
		t.Fatalf("created\n got %s\nwant %s", created.raw, wantCreated)
	}

	policy := api.call(http.MethodPut, "/v1/admin/spaces/ernesta/policy", `{
		"qualities": [60, 80, 90],
		"defaultQuality": 90,
		"allowedSourceOrigins": [{"origin": "https://uploads.example.test"}]
	}`).expect(t, http.StatusOK)
	if policy.body["generation"] != float64(2) || at(t, policy.body, "space", "policy", "defaultQuality") != float64(90) {
		t.Fatalf("policy %s", policy.raw)
	}

	resolver := api.call(http.MethodPost, "/v1/admin/spaces/ernesta/resolvers", `{"resolver": {
		"id": "media",
		"type": "template",
		"url": "https://uploads.example.test/f/{file}",
		"placeholders": {"file": {}}
	}}`).expect(t, http.StatusCreated)
	if resolver.body["generation"] != float64(3) || len(list(t, at(t, resolver.body, "space", "policy", "resolvers"))) != 1 {
		t.Fatalf("resolver %s", resolver.raw)
	}

	// A policy save carries the stored resolver list through untouched.
	kept := api.call(http.MethodPut, "/v1/admin/spaces/ernesta/policy", `{
		"qualities": [60, 80, 90],
		"defaultQuality": 80,
		"allowedSourceOrigins": [{"origin": "https://uploads.example.test"}]
	}`).expect(t, http.StatusOK)
	keptResolvers := list(t, at(t, kept.body, "space", "policy", "resolvers"))
	if len(keptResolvers) != 1 || at(t, keptResolvers[0], "id") != "media" {
		t.Fatalf("kept %s", kept.raw)
	}

	replaced := api.call(http.MethodPut, "/v1/admin/spaces/ernesta/resolvers/media", `{"resolver": {
		"id": "media",
		"type": "template",
		"url": "https://uploads.example.test/f/{file}/{size}",
		"placeholders": {"size": {"allowed": ["small", "large"]}, "file": {}}
	}}`).expect(t, http.StatusOK)
	// Placeholders are answered in the order the URL names them.
	if !strings.Contains(replaced.raw, `"resolvers":[{"id":"media","type":"template","url":"https://uploads.example.test/f/{file}/{size}","placeholders":{"file":{},"size":{"allowed":["small","large"]}}}]`) {
		t.Fatalf("replaced %s", replaced.raw)
	}

	issued := api.call(http.MethodPost, "/v1/admin/spaces/ernesta/api-tokens", `{"label": "production"}`).expect(t, http.StatusCreated)
	secret := text(t, issued.body["secret"])
	displayPrefix := text(t, at(t, issued.body, "apiToken", "displayPrefix"))
	if len(secret) < 32 || at(t, issued.body, "apiToken", "id") != float64(1) || at(t, issued.body, "apiToken", "label") != "production" {
		t.Fatalf("issued %s", issued.raw)
	}
	if !strings.HasPrefix(secret, displayPrefix) || displayPrefix == secret {
		t.Fatalf("display prefix %q is not a prefix of the secret", displayPrefix)
	}
	wantIssued := `{"generation":6,"apiToken":{"id":1,"label":"production","displayPrefix":"` + displayPrefix + `","createdAt":"2026-09-12T10:00:00.000Z"},"secret":"` + secret + `"}`
	if issued.raw != wantIssued {
		t.Fatalf("issued\n got %s\nwant %s", issued.raw, wantIssued)
	}

	key := api.call(http.MethodPost, "/v1/admin/spaces/ernesta/capability-keys", `{"keyId": "k-2026-09"}`).expect(t, http.StatusCreated)
	keySecret := text(t, key.body["secret"])
	wantKey := `{"generation":7,"capabilityKey":{"id":1,"keyId":"k-2026-09","acceptedAt":"2026-09-12T10:00:00.000Z"},"secret":"` + keySecret + `"}`
	if key.raw != wantKey {
		t.Fatalf("key\n got %s\nwant %s", key.raw, wantKey)
	}
	if decoded, err := protocol.DecodeCapabilityKey(keySecret); err != nil || len(decoded) != 32 {
		t.Fatalf("the key secret is not key material: %v", err)
	}

	detail := api.get("/v1/admin/spaces/ernesta").expect(t, http.StatusOK)
	if detail.body["generation"] != float64(7) {
		t.Fatalf("detail generation %v", detail.body["generation"])
	}
	tokens := list(t, detail.body["apiTokens"])
	keys := list(t, detail.body["capabilityKeys"])
	if len(tokens) != 1 || at(t, tokens[0], "displayPrefix") != displayPrefix || len(keys) != 1 || at(t, keys[0], "keyId") != "k-2026-09" {
		t.Fatalf("detail %s", detail.raw)
	}
	if !strings.Contains(detail.raw, `"resolverCredentials":[],"coverage":{"derivedValue":"https://uploads.example.test/","uncovered":[]},"edgeBaseUrl":"https://edge.example.test"}`) {
		t.Fatalf("detail %s", detail.raw)
	}
	if strings.Contains(detail.raw, secret) || strings.Contains(detail.raw, keySecret) {
		t.Fatal("a Space's detail repeats a secret")
	}

	revoked := api.call(http.MethodPost, "/v1/admin/spaces/ernesta/api-tokens/1/revoke", "").expect(t, http.StatusOK)
	if at(t, revoked.body, "apiToken", "revokedAt") != "2026-09-12T10:00:00.000Z" {
		t.Fatalf("revoked %s", revoked.raw)
	}
	disabled := api.call(http.MethodPost, "/v1/admin/spaces/ernesta/capability-keys/k-2026-09/disable", "").expect(t, http.StatusOK)
	if at(t, disabled.body, "capabilityKey", "disabledAt") != "2026-09-12T10:00:00.000Z" {
		t.Fatalf("disabled %s", disabled.raw)
	}

	removed := api.call(http.MethodDelete, "/v1/admin/spaces/ernesta/resolvers/media", "").expect(t, http.StatusOK)
	if len(list(t, at(t, removed.body, "space", "policy", "resolvers"))) != 0 {
		t.Fatalf("removed %s", removed.raw)
	}

	decommissioned := api.call(http.MethodPost, "/v1/admin/spaces/ernesta/decommission", "").expect(t, http.StatusOK)
	if at(t, decommissioned.body, "space", "status") != "decommissioned" ||
		at(t, decommissioned.body, "space", "decommissionedAt") != "2026-09-12T10:00:00.000Z" {
		t.Fatalf("decommissioned %s", decommissioned.raw)
	}
	overview := api.get("/v1/admin/overview").expect(t, http.StatusOK)
	if overview.body["generation"] != decommissioned.body["generation"] {
		t.Fatalf("overview generation %v after %v", overview.body["generation"], decommissioned.body["generation"])
	}
	// A decommissioned Space needs nothing of imgproxy.
	if at(t, overview.body, "coverage", "derivedValue") != "" {
		t.Fatalf("overview %s", overview.raw)
	}

	events := api.logger.named("control.http.completed")
	if got := events[len(events)-2].HTTPRoute; got != protocol.RouteAdminSpaceDecommission {
		t.Fatalf("the decommission was logged as %s", got)
	}
}

func TestNamesTheRejectedInputInTheProblemDetail(t *testing.T) {
	api := serve(t, defaults(newRegistry(t, publicSpace)))

	detail := func(response answer) string {
		t.Helper()

		return text(t, response.body["detail"])
	}

	badPolicy := api.call(http.MethodPost, "/v1/admin/spaces", `{
		"id": "second", "routeClass": "public", "qualities": [60], "defaultQuality": 75,
		"allowedSourceOrigins": [{"origin": "https://uploads.example.test"}]
	}`).expectProblem(t, http.StatusBadRequest, "request_invalid")
	if got := detail(badPolicy); got != "defaultQuality must be one of the permitted qualities" {
		t.Fatalf("detail %q", got)
	}
	const wantBadPolicy = `{"type":"https://shutter.traydr.dev/problems/request_invalid","title":"Bad Request","status":400,"code":"request_invalid","detail":"defaultQuality must be one of the permitted qualities","requestId":"`
	if !strings.HasPrefix(badPolicy.raw, wantBadPolicy) {
		t.Fatalf("problem %s", badPolicy.raw)
	}

	taken := api.call(http.MethodPost, "/v1/admin/spaces", `{
		"id": "example-public", "routeClass": "public", "qualities": [75], "defaultQuality": 75,
		"allowedSourceOrigins": [{"origin": "https://uploads.example.test"}]
	}`).expectProblem(t, http.StatusConflict, "conflict")
	if got := detail(taken); got != "the Space public identifier is already reserved" {
		t.Fatalf("detail %q", got)
	}

	missing := api.get("/v1/admin/spaces/nobody").expectProblem(t, http.StatusNotFound, "not_found")
	if got := detail(missing); got != "the Space does not exist" {
		t.Fatalf("detail %q", got)
	}

	api.call(http.MethodPut, "/v1/admin/spaces/example-public/resolvers/media", `{"resolver": {
		"id": "other", "type": "template", "url": "https://uploads.example.test/{file}", "placeholders": {"file": {}}
	}}`).expectProblem(t, http.StatusNotFound, "not_found")

	outside := api.call(http.MethodPost, "/v1/admin/spaces/example-public/resolvers", `{"resolver": {
		"id": "elsewhere", "type": "template", "url": "https://elsewhere.example.test/{file}", "placeholders": {"file": {}}
	}}`).expectProblem(t, http.StatusBadRequest, "request_invalid")
	if got := detail(outside); !strings.Contains(got, "outside allowedSourceOrigins") {
		t.Fatalf("detail %q", got)
	}

	for _, tokenID := range []string{"0", "01", "x", "-1", "1.5", "12345678901234567"} {
		badID := api.call(http.MethodPost, "/v1/admin/spaces/example-public/api-tokens/"+tokenID+"/revoke", "").
			expectProblem(t, http.StatusBadRequest, "request_invalid")
		if got := detail(badID); got != "the token identifier must be a positive integer" {
			t.Fatalf("token %s: detail %q", tokenID, got)
		}
	}
	unknownToken := api.call(http.MethodPost, "/v1/admin/spaces/example-public/api-tokens/7/revoke", "").
		expectProblem(t, http.StatusNotFound, "not_found")
	if got := detail(unknownToken); got != "the API token does not exist" {
		t.Fatalf("detail %q", got)
	}
	unknownKey := api.call(http.MethodPost, "/v1/admin/spaces/example-public/capability-keys/nothing/disable", "").
		expectProblem(t, http.StatusNotFound, "not_found")
	if got := detail(unknownKey); got != "the Capability Key does not exist" {
		t.Fatalf("detail %q", got)
	}

	notJSON := api.call(http.MethodPost, "/v1/admin/spaces", "{").expectProblem(t, http.StatusBadRequest, "request_invalid")
	if got := detail(notJSON); got != "the request body is not valid JSON" {
		t.Fatalf("detail %q", got)
	}
	empty := api.send(http.MethodPost, "/v1/admin/spaces", "application/json", []byte{}).
		expectProblem(t, http.StatusBadRequest, "request_invalid")
	if got := detail(empty); got != "the request body is not valid JSON" {
		t.Fatalf("detail %q", got)
	}

	form := api.send(http.MethodPost, "/v1/admin/spaces", "application/x-www-form-urlencoded", []byte("id=x")).
		expectProblem(t, http.StatusBadRequest, "request_invalid")
	if got := detail(form); got != "the request body must be application/json" {
		t.Fatalf("detail %q", got)
	}
	noType := api.call(http.MethodPost, "/v1/admin/spaces", "").expectProblem(t, http.StatusBadRequest, "request_invalid")
	if got := detail(noType); got != "the request body must be application/json" {
		t.Fatalf("detail %q", got)
	}

	// The media type is matched as a prefix, whatever its case or parameters.
	api.send(http.MethodPost, "/v1/admin/spaces/example-public/api-tokens", "Application/JSON; charset=utf-8", []byte(`{"label":"typed"}`)).
		expect(t, http.StatusCreated)

	// An unknown key is submitted text; the detail names the location, never the key.
	unknownField := api.call(http.MethodPost, "/v1/admin/spaces/example-public/api-tokens",
		`{"label": "x", "https://leak.example/?token=secret": "everything"}`).
		expectProblem(t, http.StatusBadRequest, "request_invalid")
	if !strings.Contains(unknownField.raw, `"detail":"the document has an unknown field"`) || strings.Contains(unknownField.raw, "leak.example") {
		t.Fatalf("problem %s", unknownField.raw)
	}

	wrongType := api.call(http.MethodPost, "/v1/admin/spaces/example-public/api-tokens", `{"label": 7}`).
		expectProblem(t, http.StatusBadRequest, "request_invalid")
	if got := detail(wrongType); got != "label: Invalid input: expected string, received number" {
		t.Fatalf("detail %q", got)
	}

	testWithoutReference := api.call(http.MethodPost, "/v1/admin/spaces/example-public/resolvers/media/test", `{"reference": []}`).
		expectProblem(t, http.StatusBadRequest, "request_invalid")
	if got := detail(testWithoutReference); got != "reference: Too small: expected array to have >=1 items" {
		t.Fatalf("detail %q", got)
	}

	huge := api.call(http.MethodPost, "/v1/admin/spaces", `{"id":"`+strings.Repeat("x", 40_000)+`"}`).
		expectProblem(t, http.StatusRequestEntityTooLarge, "payload_too_large")
	if huge.body["title"] != "Content Too Large" {
		t.Fatalf("problem %s", huge.raw)
	}

	// Nothing a request carried reached the log.
	for _, event := range api.logger.named("control.http.completed") {
		if event.HTTPRoute != protocol.UnmatchedRoute && !protocol.IsControlRoute(event.HTTPRoute) {
			t.Fatalf("an event names %q", event.HTTPRoute)
		}
	}
}

// failingAfterIssue is a registry whose reads fail once a credential has been
// issued, as a database that went away right after the commit would.
type failingAfterIssue struct {
	registry.Registry

	mutex  sync.Mutex
	issued bool
}

var errReadUnavailable = errors.New("read unavailable after commit")

func (failing *failingAfterIssue) readable() error {
	failing.mutex.Lock()
	defer failing.mutex.Unlock()

	if failing.issued {
		return errReadUnavailable
	}

	return nil
}

func (failing *failingAfterIssue) markIssued() {
	failing.mutex.Lock()
	defer failing.mutex.Unlock()

	failing.issued = true
}

func (failing *failingAfterIssue) IssueAPIToken(ctx context.Context, spaceID string, label string, supplied *string) (registry.Mutation[registry.IssuedAPIToken], error) {
	issued, err := failing.Registry.IssueAPIToken(ctx, spaceID, label, supplied)
	if err == nil {
		failing.markIssued()
	}

	return issued, err
}

func (failing *failingAfterIssue) AddCapabilityKey(ctx context.Context, spaceID string, keyID string, supplied []byte) (registry.Mutation[registry.IssuedCapabilityKey], error) {
	issued, err := failing.Registry.AddCapabilityKey(ctx, spaceID, keyID, supplied)
	if err == nil {
		failing.markIssued()
	}

	return issued, err
}

func (failing *failingAfterIssue) Space(ctx context.Context, spaceID string) (*registry.SpaceRecord, error) {
	if err := failing.readable(); err != nil {
		return nil, err
	}

	return failing.Registry.Space(ctx, spaceID)
}

func (failing *failingAfterIssue) Generation(ctx context.Context) (registry.Generation, error) {
	if err := failing.readable(); err != nil {
		return registry.Generation{}, err
	}

	return failing.Registry.Generation(ctx)
}

func (failing *failingAfterIssue) ListAPITokens(ctx context.Context, spaceID string) ([]registry.APITokenSummary, error) {
	if err := failing.readable(); err != nil {
		return nil, err
	}

	return failing.Registry.ListAPITokens(ctx, spaceID)
}

func (failing *failingAfterIssue) ListCapabilityKeys(ctx context.Context, spaceID string) ([]registry.CapabilityKeySummary, error) {
	if err := failing.readable(); err != nil {
		return nil, err
	}

	return failing.Registry.ListCapabilityKeys(ctx, spaceID)
}

func TestAnswersAnIssuedSecretFromTheMutationAlone(t *testing.T) {
	failing := &failingAfterIssue{Registry: newRegistry(t, publicSpace)}
	api := serve(t, defaults(failing))

	issued := api.call(http.MethodPost, "/v1/admin/spaces/example-public/api-tokens", `{"label": "deploy"}`).expect(t, http.StatusCreated)
	if issued.body["generation"] != float64(2) || len(text(t, issued.body["secret"])) < 32 {
		t.Fatalf("issued %s", issued.raw)
	}

	key := api.call(http.MethodPost, "/v1/admin/spaces/example-public/capability-keys", `{"keyId": "k1"}`).expect(t, http.StatusCreated)
	if key.body["generation"] != float64(3) || text(t, key.body["secret"]) == "" {
		t.Fatalf("key %s", key.raw)
	}

	// A read that fails for a reason the registry did not name is a defect: 500,
	// by type name only, and never a retryable status.
	fault := api.get("/v1/admin/spaces/example-public")
	if fault.status != http.StatusInternalServerError || fault.raw != `{"error":{"code":"internal_error"}}` {
		t.Fatalf("a failed read answered %d %s", fault.status, fault.raw)
	}
	failures := api.logger.named("control.service.failed")
	if len(failures) != 1 || failures[0].HTTPRoute != protocol.RouteAdminSpace || strings.Contains(failures[0].ErrorType, "unavailable") {
		t.Fatalf("failure events %+v", failures)
	}
}

func TestAnswersARegistryThatCannotSealAsUnavailableWithoutDetail(t *testing.T) {
	pool := dbtest.New(t)
	unsealed, err := registry.NewPostgres(pool, registry.Options{Clock: clock.Fixed(fixedNow)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unsealed.Wait)

	api := serve(t, defaults(unsealed))
	api.call(http.MethodPost, "/v1/admin/spaces", `{
		"id": "plain", "routeClass": "public", "qualities": [75], "defaultQuality": 75,
		"allowedSourceOrigins": [{"origin": "https://uploads.example.test"}]
	}`).expect(t, http.StatusCreated)

	refused := api.call(http.MethodPost, "/v1/admin/spaces/plain/capability-keys", `{"keyId": "k1"}`).
		expectProblem(t, http.StatusServiceUnavailable, "service_unavailable")
	if _, explained := refused.body["detail"]; explained {
		t.Fatalf("an unavailable registry was explained: %s", refused.raw)
	}
}

// probeCall is one call a recording probe received.
type probeCall struct {
	locator string
	address string
	timeout time.Duration
}

type recordingProbe struct {
	mutex  sync.Mutex
	calls  []probeCall
	answer addressguard.LocationProbe
	err    error
}

func (probe *recordingProbe) probe(_ context.Context, locator string, address string, timeout time.Duration) (addressguard.LocationProbe, error) {
	probe.mutex.Lock()
	defer probe.mutex.Unlock()

	probe.calls = append(probe.calls, probeCall{locator, address, timeout})

	return probe.answer, probe.err
}

func publicLookup(context.Context, string) ([]string, error) {
	return []string{"93.184.216.34"}, nil
}

// sealedPresign stands in for the S3 presigner: a location under the Space's
// allowed bucket whose query carries a signature that must never be reported.
func sealedPresign(_ protocol.Resolver, _ registry.ResolverCredential, key string, _ time.Duration, _ time.Time) (string, error) {
	return "https://objects.example.test/example-bucket/" + key + "?X-Amz-Signature=sealed", nil
}

const s3Resolver = `{
	"resolver": {
		"id": "originals",
		"type": "s3",
		"endpoint": "https://objects.example.test",
		"region": "auto",
		"bucket": "example-bucket",
		"pathStyle": true,
		"keyTemplate": "{key}"
	},
	"credential": {"accessKeyId": "AKIAEXAMPLE", "secretAccessKey": "secret-value"}
}`

func TestTestsAResolverByHostOnlyNeverBySignedLocation(t *testing.T) {
	stored := newRegistry(t, publicSpace)
	probe := &recordingProbe{answer: addressguard.LocationProbe{
		Status:       206,
		ContentType:  "image/jpeg",
		ContentRange: "bytes 0-0/12345",
	}}

	runtime := defaults(stored)
	runtime.Resolvers = resolvers.New(stored, sealedPresign)
	runtime.ProbeLocation = probe.probe
	runtime.AddressLookup = publicLookup
	api := serve(t, runtime)

	created := api.call(http.MethodPost, "/v1/admin/spaces/example-public/resolvers", s3Resolver).expect(t, http.StatusCreated)
	if !strings.Contains(created.raw, `"resolvers":[{"id":"originals","type":"s3","endpoint":"https://objects.example.test","region":"auto","bucket":"example-bucket","pathStyle":true,"keyTemplate":"{key}"}]`) {
		t.Fatalf("created %s", created.raw)
	}
	if strings.Contains(created.raw, "secret-value") || strings.Contains(created.raw, "AKIAEXAMPLE") {
		t.Fatalf("a mutation repeats the credential: %s", created.raw)
	}

	detail := api.get("/v1/admin/spaces/example-public").expect(t, http.StatusOK)
	if !strings.Contains(detail.raw, `"resolverCredentials":[{"resolverId":"originals","accessKeyId":"AKIAEXAMPLE","updatedAt":"2026-09-12T10:00:00.000Z"}]`) {
		t.Fatalf("detail %s", detail.raw)
	}
	if strings.Contains(detail.raw, "secret-value") {
		t.Fatal("a Space's detail repeats a credential's secret")
	}

	result := api.call(http.MethodPost, "/v1/admin/spaces/example-public/resolvers/originals/test", `{"reference": ["photo.jpg"]}`).
		expect(t, http.StatusOK)
	const want = `{"outcome":"ok","message":"The location answered with bytes.","sourceId":"originals/photo.jpg","host":"objects.example.test","status":206,"contentType":"image/jpeg","contentLength":12345}`
	if result.raw != want {
		t.Fatalf("result\n got %s\nwant %s", result.raw, want)
	}
	if len(probe.calls) != 1 {
		t.Fatalf("%d probes", len(probe.calls))
	}
	call := probe.calls[0]
	if !strings.Contains(call.locator, "X-Amz-Signature=sealed") || call.address != "93.184.216.34" || call.timeout != 5*time.Second {
		t.Fatalf("probe %+v", call)
	}

	api.call(http.MethodPost, "/v1/admin/spaces/example-public/resolvers/nothing/test", `{"reference": ["photo.jpg"]}`).
		expectProblem(t, http.StatusNotFound, "not_found")
	api.call(http.MethodPost, "/v1/admin/spaces/nobody/resolvers/originals/test", `{"reference": ["photo.jpg"]}`).
		expectProblem(t, http.StatusNotFound, "not_found")

	// A replace without a credential keeps the stored pair.
	api.call(http.MethodPut, "/v1/admin/spaces/example-public/resolvers/originals", `{"resolver": {
		"id": "originals", "type": "s3", "endpoint": "https://objects.example.test", "region": "eu-west-1",
		"bucket": "example-bucket", "pathStyle": true, "keyTemplate": "{key}"
	}}`).expect(t, http.StatusOK)
	credential, err := stored.ResolverCredential(context.Background(), "example-public", "originals")
	if err != nil || credential == nil || credential.SecretAccessKey != "secret-value" {
		t.Fatalf("the stored credential after a replace: %+v, %v", credential, err)
	}
}

// fixedResolution is a resolver service that answers every reference the same way.
type fixedResolution struct {
	resolution resolvers.Resolution
	err        error
	inputs     []resolvers.Input
}

func (fixed *fixedResolution) Resolve(_ context.Context, input resolvers.Input) (resolvers.Resolution, error) {
	fixed.inputs = append(fixed.inputs, input)

	return fixed.resolution, fixed.err
}

func TestReportsWhyAResolverTestFailed(t *testing.T) {
	stored := newRegistry(t, `{
		"id": "example-public",
		"routeClass": "public",
		"qualities": [75],
		"defaultQuality": 75,
		"allowedSourceOrigins": [{"origin": "https://uploads.example.test"}],
		"resolvers": [{"id": "media", "type": "template", "url": "https://uploads.example.test/f/{file}", "placeholders": {"file": {}}}]
	}`)
	const path = "/v1/admin/spaces/example-public/resolvers/media/test"
	const reference = `{"reference": ["photo.jpg"]}`

	test := func(t *testing.T, configure func(runtime *adminapi.Runtime)) string {
		t.Helper()

		runtime := defaults(stored)
		runtime.Resolvers = resolvers.New(stored, sealedPresign)
		runtime.AddressLookup = publicLookup
		runtime.ProbeLocation = (&recordingProbe{answer: addressguard.LocationProbe{Status: 200}}).probe
		configure(&runtime)

		return serve(t, runtime).call(http.MethodPost, path, reference).expect(t, http.StatusOK).raw
	}

	cases := []struct {
		name      string
		configure func(runtime *adminapi.Runtime)
		want      string
	}{
		{
			name:      "no resolver service",
			configure: func(runtime *adminapi.Runtime) { runtime.Resolvers = nil },
			want:      `{"outcome":"failed","message":"Resolver testing is not configured on this Control."}`,
		},
		{
			name: "a reference outside the grammar",
			configure: func(runtime *adminapi.Runtime) {
				runtime.Resolvers = &fixedResolution{resolution: resolvers.Resolution{Outcome: resolvers.NotFound}}
			},
			want: `{"outcome":"failed","message":"The reference does not fit this resolver: wrong segment count, grammar, or value."}`,
		},
		{
			name: "a location outside the allowlist",
			configure: func(runtime *adminapi.Runtime) {
				runtime.Resolvers = &fixedResolution{resolution: resolvers.Resolution{Outcome: resolvers.NotAllowed}}
			},
			want: `{"outcome":"failed","message":"The location is outside the allowed source origins."}`,
		},
		{
			name: "no usable credential",
			configure: func(runtime *adminapi.Runtime) {
				runtime.Resolvers = &fixedResolution{resolution: resolvers.Resolution{Outcome: resolvers.ConfigurationError}}
			},
			want: `{"outcome":"failed","message":"The resolver has no usable credential."}`,
		},
		{
			name: "a private address",
			configure: func(runtime *adminapi.Runtime) {
				runtime.AddressLookup = func(context.Context, string) ([]string, error) {
					return []string{"93.184.216.34", "10.0.0.8"}, nil
				}
				runtime.ProbeLocation = func(context.Context, string, string, time.Duration) (addressguard.LocationProbe, error) {
					t.Error("a private location was probed")

					return addressguard.LocationProbe{}, nil
				}
			},
			want: `{"outcome":"failed","message":"The location resolves to a private or loopback address, which Control will not fetch.","sourceId":"media/photo.jpg","host":"uploads.example.test"}`,
		},
		{
			name: "a host that does not resolve",
			configure: func(runtime *adminapi.Runtime) {
				runtime.AddressLookup = func(context.Context, string) ([]string, error) {
					return nil, errors.New("no such host")
				}
			},
			want: `{"outcome":"failed","message":"The location resolves to a private or loopback address, which Control will not fetch.","sourceId":"media/photo.jpg","host":"uploads.example.test"}`,
		},
		{
			name: "a probe that fails",
			configure: func(runtime *adminapi.Runtime) {
				runtime.ProbeLocation = (&recordingProbe{err: errors.New("connection reset by 10.0.0.8")}).probe
			},
			want: `{"outcome":"failed","message":"The location could not be fetched within five seconds.","sourceId":"media/photo.jpg","host":"uploads.example.test"}`,
		},
		{
			name: "a location that answers an error",
			configure: func(runtime *adminapi.Runtime) {
				runtime.ProbeLocation = (&recordingProbe{answer: addressguard.LocationProbe{
					Status:        403,
					ContentType:   "application/xml; charset=utf-8",
					ContentLength: "243",
				}}).probe
			},
			want: `{"outcome":"failed","message":"The location answered 403.","sourceId":"media/photo.jpg","host":"uploads.example.test","status":403,"contentType":"application/xml","contentLength":243}`,
		},
		{
			name: "a full answer without a usable type or length",
			configure: func(runtime *adminapi.Runtime) {
				runtime.ProbeLocation = (&recordingProbe{answer: addressguard.LocationProbe{
					Status:        200,
					ContentType:   "not a media type",
					ContentRange:  "bytes 0-0/*",
					ContentLength: "many",
				}}).probe
			},
			want: `{"outcome":"ok","message":"The location answered with bytes.","sourceId":"media/photo.jpg","host":"uploads.example.test","status":200}`,
		},
		{
			name: "a range total is preferred to the length of the one byte",
			configure: func(runtime *adminapi.Runtime) {
				runtime.ProbeLocation = (&recordingProbe{answer: addressguard.LocationProbe{
					Status:        206,
					ContentRange:  "bytes 0-0/0",
					ContentLength: "1",
				}}).probe
			},
			want: `{"outcome":"ok","message":"The location answered with bytes.","sourceId":"media/photo.jpg","host":"uploads.example.test","status":206,"contentLength":0}`,
		},
		{
			name: "a port other than the default is part of the host",
			configure: func(runtime *adminapi.Runtime) {
				runtime.Resolvers = &fixedResolution{resolution: resolvers.Resolution{
					Outcome:  resolvers.Resolved,
					SourceID: "media/photo.jpg",
					Locator:  "https://Objects.Example.Test:8443/a?X-Amz-Signature=sealed",
				}}
			},
			want: `{"outcome":"ok","message":"The location answered with bytes.","sourceId":"media/photo.jpg","host":"objects.example.test:8443","status":200}`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := test(t, testCase.configure); got != testCase.want {
				t.Fatalf("result\n got %s\nwant %s", got, testCase.want)
			}
		})
	}
}

func TestResolvesATestReferenceAsARequestWould(t *testing.T) {
	stored := newRegistry(t, `{
		"id": "example-public",
		"routeClass": "public",
		"qualities": [75],
		"defaultQuality": 75,
		"allowedSourceOrigins": [{"origin": "https://uploads.example.test"}],
		"resolvers": [{"id": "media", "type": "template", "url": "https://uploads.example.test/f/{file}", "placeholders": {"file": {}}}]
	}`)
	fixed := &fixedResolution{resolution: resolvers.Resolution{Outcome: resolvers.NotFound}}

	runtime := defaults(stored)
	runtime.Resolvers = fixed
	api := serve(t, runtime)
	api.call(http.MethodPost, "/v1/admin/spaces/example-public/resolvers/media/test", `{"reference": ["a", "b"]}`).expect(t, http.StatusOK)

	if len(fixed.inputs) != 1 {
		t.Fatalf("%d resolutions", len(fixed.inputs))
	}
	input := fixed.inputs[0]
	if input.Policy.ID != "example-public" || input.ResolverID != "media" || strings.Join(input.Reference, ",") != "a,b" ||
		input.Lifetime != time.Minute || !input.Now.Equal(fixedNow) || input.Credential.Outcome != registry.CredentialUnread {
		t.Fatalf("input %+v", input)
	}

	// A registry refusal met while resolving is mapped like any other.
	fixed.err = &registry.Error{Code: registry.CodeUnavailable, Message: "Capability Key encryption is not configured"}
	api.call(http.MethodPost, "/v1/admin/spaces/example-public/resolvers/media/test", `{"reference": ["a"]}`).
		expectProblem(t, http.StatusServiceUnavailable, "service_unavailable")

	// Any other failure to resolve is a defect.
	fixed.err = resolvers.ErrCredentialUnreadable
	fault := api.call(http.MethodPost, "/v1/admin/spaces/example-public/resolvers/media/test", `{"reference": ["a"]}`)
	if fault.status != http.StatusInternalServerError {
		t.Fatalf("an unreadable credential answered %d", fault.status)
	}
}
