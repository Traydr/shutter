package jobapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shutter/internal/clock"
	"shutter/internal/control"
	"shutter/internal/control/jobapi"
	"shutter/internal/database"
	"shutter/internal/database/dbtest"
	"shutter/internal/jobs"
	"shutter/internal/protocol"
	"shutter/internal/purge"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
	"shutter/internal/telemetry"
)

const (
	keyID       = "test-key"
	spaceToken  = "ssssssssssssssssssssssssssssssss"
	videoToken  = "vvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvv"
	publicToken = "pppppppppppppppppppppppppppppppp"

	privateSpace = "example-private"
	publicSpace  = "example-public"

	v1Job = "/v1/spaces/example-private/sources/source-1/previews/video"
	claim = "/internal/v1/executors/video/claim"
)

var (
	now = time.Date(2026, 7, 11, 0, 0, 0, 0, time.UTC)

	errUnavailable = errors.New("database unavailable")
)

func capabilityKey() []byte {
	key := make([]byte, 32)
	for index := range key {
		key[index] = byte(index)
	}

	return key
}

// emitted is one event the recording logger received.
type emitted struct {
	level telemetry.Level
	event protocol.Event
}

// recordingLogger keeps every event, sanitized as the service's logger would.
type recordingLogger struct {
	mutex  sync.Mutex
	events []emitted
}

func (logger *recordingLogger) Emit(level telemetry.Level, event protocol.Event) {
	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	logger.events = append(logger.events, emitted{level, event.Sanitize()})
}

func (logger *recordingLogger) Shutdown(context.Context) error { return nil }

// named returns every event with the name, oldest first.
func (logger *recordingLogger) named(name string) []emitted {
	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	found := []emitted{}
	for _, entry := range logger.events {
		if entry.event.Event == name {
			found = append(found, entry)
		}
	}

	return found
}

// scheduled is one ScheduleDispatch call.
type scheduled struct {
	kind protocol.PreviewKind
	at   time.Time
}

// recordingDispatch records the drains the routes ask for.
type recordingDispatch struct {
	mutex     sync.Mutex
	drains    []protocol.PreviewKind
	scheduled []scheduled
}

func (dispatch *recordingDispatch) Dispatch(kind protocol.PreviewKind) {
	dispatch.mutex.Lock()
	defer dispatch.mutex.Unlock()

	dispatch.drains = append(dispatch.drains, kind)
}

func (dispatch *recordingDispatch) ScheduleDispatch(kind protocol.PreviewKind, at time.Time) {
	dispatch.mutex.Lock()
	defer dispatch.mutex.Unlock()

	dispatch.scheduled = append(dispatch.scheduled, scheduled{kind, at})
}

// purgeFunc is a SourcePurger made of one function.
type purgeFunc func(ctx context.Context, source purge.Source) error

func (run purgeFunc) Purge(ctx context.Context, source purge.Source) error { return run(ctx, source) }

// resolveFunc is a resolver service made of one function.
type resolveFunc func(ctx context.Context, input resolvers.Input) (resolvers.Resolution, error)

func (resolve resolveFunc) Resolve(ctx context.Context, input resolvers.Input) (resolvers.Resolution, error) {
	return resolve(ctx, input)
}

// faultyRegistry is the Postgres registry with switches that make single reads
// fail or come back empty, and counters for the two authorization reads.
type faultyRegistry struct {
	registry.Registry

	failAuthorize      bool
	failAuthorization  bool
	spaceAuthorization func() (*registry.Authorization, error)

	plainReads int
	keyedReads int
}

func (faulty *faultyRegistry) AuthorizeSpaceRequest(ctx context.Context, request registry.SpaceRequest) (registry.Access, *registry.Grant, error) {
	faulty.plainReads++
	if faulty.failAuthorize {
		return registry.AccessMissing, nil, errUnavailable
	}

	return faulty.Registry.AuthorizeSpaceRequest(ctx, request)
}

func (faulty *faultyRegistry) AuthorizeSpaceRequestWithKeys(ctx context.Context, request registry.SpaceRequest) (registry.Access, *registry.Authorization, error) {
	faulty.keyedReads++

	return faulty.Registry.AuthorizeSpaceRequestWithKeys(ctx, request)
}

func (faulty *faultyRegistry) SpaceAuthorization(ctx context.Context, spaceID string) (*registry.Authorization, error) {
	if faulty.failAuthorization {
		return nil, errUnavailable
	}
	if faulty.spaceAuthorization != nil {
		return faulty.spaceAuthorization()
	}

	return faulty.Registry.SpaceAuthorization(ctx, spaceID)
}

// faultyLifecycle is the Postgres ledger with switches that make one call fail.
type faultyLifecycle struct {
	jobs.Lifecycle

	failRead   bool
	failSubmit bool
	failClaim  bool
}

func (faulty *faultyLifecycle) Read(ctx context.Context, identity jobs.Identity) (*jobs.View, error) {
	if faulty.failRead {
		return nil, errUnavailable
	}

	return faulty.Lifecycle.Read(ctx, identity)
}

func (faulty *faultyLifecycle) Submit(ctx context.Context, submission jobs.Submission, at time.Time) (jobs.SubmissionResult, error) {
	if faulty.failSubmit {
		return jobs.SubmissionResult{}, errUnavailable
	}

	return faulty.Lifecycle.Submit(ctx, submission, at)
}

func (faulty *faultyLifecycle) Claim(ctx context.Context, kind protocol.PreviewKind, at time.Time) (*jobs.Claimed, error) {
	if faulty.failClaim {
		return nil, errUnavailable
	}

	return faulty.Lifecycle.Claim(ctx, kind, at)
}

// queryLog records every statement a pool sends, so a test can pin how many
// round trips a route costs.
type queryLog struct {
	mutex      sync.Mutex
	statements []string
}

func (log *queryLog) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	log.mutex.Lock()
	defer log.mutex.Unlock()
	log.statements = append(log.statements, data.SQL)

	return ctx
}

func (log *queryLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (log *queryLog) reset() {
	log.mutex.Lock()
	defer log.mutex.Unlock()
	log.statements = nil
}

func (log *queryLog) count() int {
	log.mutex.Lock()
	defer log.mutex.Unlock()

	return len(log.statements)
}

// newRecordedPool opens a small pool on its own migrated database and records
// every statement it sends.
func newRecordedPool(t *testing.T) (*pgxpool.Pool, *queryLog) {
	t.Helper()

	url := dbtest.NewURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := database.MigrateURL(ctx, url); err != nil {
		t.Fatalf("migrate the test database: %v", err)
	}

	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	log := &queryLog{}
	config.MaxConns = 4
	config.ConnConfig.Tracer = log

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	return pool, log
}

// harness is the job routes on a router, over the real registry and ledger on
// one fresh database, with a fixed clock.
type harness struct {
	t         *testing.T
	router    *control.Router
	runtime   jobapi.Runtime
	logger    *recordingLogger
	dispatch  *recordingDispatch
	postgres  *registry.Postgres
	registry  *faultyRegistry
	ledger    *jobs.Postgres
	lifecycle *faultyLifecycle
	queries   *queryLog
	// at is what the routes' clock reports; a test moves it to let time pass.
	at time.Time
}

func privatePolicy() protocol.SpacePolicy {
	return protocol.SpacePolicy{
		ID:             privateSpace,
		RouteClass:     protocol.RoutePrivate,
		Qualities:      []int{75},
		DefaultQuality: 75,
		AllowedSourceOrigins: []protocol.SourceOriginRule{
			{Origin: "https://sources.example.com", PathPrefix: "/private"},
		},
	}
}

func mediaResolver() protocol.Resolver {
	return protocol.Resolver{
		ID:          "media",
		Type:        protocol.ResolverS3,
		Endpoint:    "https://objects.example.test",
		Region:      "auto",
		Bucket:      "example-bucket",
		PathStyle:   true,
		KeyTemplate: "originals/{key}",
	}
}

func publicPolicy() protocol.SpacePolicy {
	return protocol.SpacePolicy{
		ID:             publicSpace,
		RouteClass:     protocol.RoutePublic,
		Qualities:      []int{75},
		DefaultQuality: 75,
		AllowedSourceOrigins: []protocol.SourceOriginRule{
			{Origin: "https://sources.example.com"},
			{Origin: "https://objects.example.test", PathPrefix: "/example-bucket"},
		},
	}
}

// fakePresign stands in for Signature Version 4: it shows the key and lifetime
// it was asked to sign.
func fakePresign(_ protocol.Resolver, _ registry.ResolverCredential, key string, lifetime time.Duration, _ time.Time) (string, error) {
	return fmt.Sprintf(
		"https://objects.example.test/example-bucket/%s?X-Amz-Expires=%d&X-Amz-Signature=sealed",
		key, int64(lifetime/time.Second),
	), nil
}

// option adjusts the runtime before the routes are registered.
type option func(test *harness)

func withPurge(purger jobapi.SourcePurger) option {
	return func(test *harness) { test.runtime.Purge = purger }
}

func withResolvers(service resolvers.Service) option {
	return func(test *harness) { test.runtime.Resolvers = service }
}

func newHarness(t *testing.T, options ...option) *harness {
	t.Helper()

	pool, queries := newRecordedPool(t)
	ctx := context.Background()

	postgres, err := registry.NewPostgres(pool, registry.Options{EncryptionKey: capabilityKey(), Clock: clock.Fixed(now)})
	if err != nil {
		t.Fatalf("open the registry: %v", err)
	}
	// Registered after the pool's close, so usage writes land before it runs.
	t.Cleanup(postgres.Wait)

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("prepare the registry: %v", err)
		}
	}
	_, err = postgres.CreateSpace(ctx, privatePolicy(), nil)
	must(err)
	_, err = postgres.CreateSpace(ctx, publicPolicy(), nil)
	must(err)

	privateToken, applicationToken := spaceToken, publicToken
	_, err = postgres.IssueAPIToken(ctx, privateSpace, "test", &privateToken)
	must(err)
	_, err = postgres.AddCapabilityKey(ctx, privateSpace, keyID, capabilityKey())
	must(err)
	_, err = postgres.IssueAPIToken(ctx, publicSpace, "test", &applicationToken)
	must(err)

	resolver := mediaResolver()
	_, err = postgres.EditResolver(ctx, publicSpace, registry.ResolverChange{
		ResolverID: "media",
		Resolver:   &resolver,
		Credential: &registry.ResolverCredentialInput{ResolverID: "media", AccessKeyID: "AKIA", SecretAccessKey: "s"},
		Create:     true,
	})
	must(err)

	test := &harness{
		t:        t,
		logger:   &recordingLogger{},
		dispatch: &recordingDispatch{},
		postgres: postgres,
		registry: &faultyRegistry{Registry: postgres},
		ledger:   jobs.NewPostgres(pool),
		queries:  queries,
		at:       now,
	}
	test.lifecycle = &faultyLifecycle{Lifecycle: test.ledger}
	test.runtime = jobapi.Runtime{
		Logger:    test.logger,
		Lifecycle: test.lifecycle,
		Now:       func() time.Time { return test.at },
		Registry:  test.registry,
		ExecutorToken: func(kind protocol.PreviewKind) string {
			if kind == protocol.KindVideo {
				return videoToken
			}

			return ""
		},
		Dispatch:  test.dispatch,
		Resolvers: resolvers.New(postgres, fakePresign),
	}
	for _, apply := range options {
		apply(test)
	}

	test.router = control.NewRouter(test.logger)
	jobapi.Register(test.router, test.runtime)

	return test
}

// call is one request to the routes.
type call struct {
	method string
	target string
	// token is sent as a bearer token unless it is empty.
	token string
	// body is sent as JSON unless contentType says otherwise; "" sends none.
	body        string
	contentType string
	// ctx is the request's context; a nil one is never canceled.
	ctx context.Context
}

// answer is the response to a call.
type answer struct {
	status int
	header http.Header
	body   []byte
}

func (test *harness) do(request call) answer {
	test.t.Helper()

	var body io.Reader
	if request.body != "" {
		body = strings.NewReader(request.body)
	}
	raw := httptest.NewRequest(request.method, request.target, body)
	if request.token != "" {
		raw.Header.Set("Authorization", "Bearer "+request.token)
	}
	switch {
	case request.contentType != "":
		raw.Header.Set("Content-Type", request.contentType)
	case request.body != "":
		raw.Header.Set("Content-Type", "application/json")
	}

	if request.ctx != nil {
		raw = raw.WithContext(request.ctx)
	}

	recorder := httptest.NewRecorder()
	test.router.ServeHTTP(recorder, raw)

	return answer{status: recorder.Code, header: recorder.Header(), body: recorder.Body.Bytes()}
}

func (test *harness) get(target string, token string) answer {
	test.t.Helper()

	return test.do(call{method: http.MethodGet, target: target, token: token})
}

func (test *harness) put(target string, token string, body string) answer {
	test.t.Helper()

	return test.do(call{method: http.MethodPut, target: target, token: token, body: body})
}

func (test *harness) post(target string, token string, body string) answer {
	test.t.Helper()

	return test.do(call{method: http.MethodPost, target: target, token: token, body: body})
}

func (response answer) wantStatus(t *testing.T, status int) {
	t.Helper()

	if response.status != status {
		t.Fatalf("status %d, want %d; body %s", response.status, status, response.body)
	}
}

// wantBody compares the body byte for byte, which is what the recorded parity
// scenario does.
func (response answer) wantBody(t *testing.T, body string) {
	t.Helper()

	if string(response.body) != body {
		t.Fatalf("body %s, want %s", response.body, body)
	}
}

func (response answer) wantFailure(t *testing.T, status int, code string) {
	t.Helper()

	response.wantStatus(t, status)
	response.wantBody(t, `{"error":{"code":"`+code+`"}}`)
	if got := response.header.Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("cache-control %q on a failure", got)
	}
	if got := response.header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("content-type %q on a failure", got)
	}
}

func (response answer) wantHeader(t *testing.T, name string, value string) {
	t.Helper()

	if got := response.header.Get(name); got != value {
		t.Fatalf("%s is %q, want %q", name, got, value)
	}
}

// work is the claim an Executor was handed.
type work struct {
	SpaceID              string                      `json:"spaceId"`
	SourceID             string                      `json:"sourceId"`
	Kind                 string                      `json:"kind"`
	Locator              string                      `json:"locator"`
	OutputKey            string                      `json:"outputKey"`
	ProcessingToken      string                      `json:"processingToken"`
	ExecutionCycle       int64                       `json:"executionCycle"`
	AttemptNumber        int64                       `json:"attemptNumber"`
	AllowedSourceOrigins []protocol.SourceOriginRule `json:"allowedSourceOrigins"`
}

func (response answer) work(t *testing.T) work {
	t.Helper()

	response.wantStatus(t, http.StatusOK)

	var claimed work
	if err := json.Unmarshal(response.body, &claimed); err != nil {
		t.Fatalf("read the claim: %v", err)
	}

	return claimed
}

// capability issues a preview-job capability for the private Space's source-1.
func capability(t *testing.T) string {
	t.Helper()

	return issue(t, privateSpace, "source-1", "https://sources.example.com/private/originals/source-1.mp4", now.Unix()+3_600)
}

func issue(t *testing.T, spaceID string, sourceID string, locator string, expiresAt int64) string {
	t.Helper()

	token, err := protocol.IssueSourceCapability(protocol.SourceCapabilityClaims{
		SpaceID:   spaceID,
		SourceID:  sourceID,
		Purpose:   protocol.PurposePreviewJob,
		Kind:      protocol.KindVideo,
		Locator:   locator,
		IssuedAt:  now.Unix() - 60,
		ExpiresAt: expiresAt,
	}, keyID, capabilityKey())
	if err != nil {
		t.Fatalf("issue a capability: %v", err)
	}

	return token
}

func submission(t *testing.T) string {
	t.Helper()

	return `{"sourceCapability":"` + capability(t) + `"}`
}

func completion(claimed work) string {
	body, _ := json.Marshal(map[string]any{
		"processingToken": claimed.ProcessingToken,
		"masterKey":       claimed.OutputKey,
		"width":           1920,
		"height":          1080,
		"format":          "webp",
		"objectEtag":      "etag-1",
	})

	return string(body)
}

func executorRoute(spaceID string, escapedSourceID string, action string) string {
	return "/internal/v1/executors/video/jobs/" + spaceID + "/" + escapedSourceID + "/" + action
}

func (test *harness) read(identity jobs.Identity) jobs.View {
	test.t.Helper()

	view, err := test.ledger.Read(context.Background(), identity)
	if err != nil {
		test.t.Fatalf("read the job: %v", err)
	}
	if view == nil {
		test.t.Fatalf("no job for %+v", identity)
	}

	return *view
}
