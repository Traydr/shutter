package optimize_test

import (
	"context"
	"crypto/rand"
	"errors"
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
	"shutter/internal/control/optimize"
	"shutter/internal/database"
	"shutter/internal/database/dbtest"
	"shutter/internal/imgproxy"
	"shutter/internal/protocol"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
	"shutter/internal/telemetry"
)

var (
	originToken    = strings.Repeat("a", 32)
	imgproxySecret = strings.Repeat("s", 32)
	fixedNow       = time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
)

const (
	optimizePath = "/internal/v2/optimize"
	resolvePath  = "/internal/v2/resolve"
)

// emitted is one event as the service's logger would receive it.
type emitted struct {
	level telemetry.Level
	event protocol.Event
}

type recordingLogger struct {
	mutex  sync.Mutex
	events []emitted
}

func (logger *recordingLogger) Emit(level telemetry.Level, event protocol.Event) {
	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	logger.events = append(logger.events, emitted{level, event})
}

func (logger *recordingLogger) Shutdown(context.Context) error { return nil }

func (logger *recordingLogger) all() []emitted {
	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	return append([]emitted{}, logger.events...)
}

// seen is one request imgproxy received.
type seen struct {
	path          string
	authorization string
}

// imgproxyStub stands in for imgproxy: it records every request and answers
// with respond, a WebP-typed body by default.
type imgproxyStub struct {
	server *httptest.Server

	mutex    sync.Mutex
	requests []seen
	respond  http.HandlerFunc
}

func newImgproxy(t *testing.T) *imgproxyStub {
	t.Helper()

	stub := &imgproxyStub{}
	stub.respond = func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "image/webp")
		_, _ = writer.Write([]byte("RIFF"))
	}
	stub.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		stub.mutex.Lock()
		stub.requests = append(stub.requests, seen{path: request.URL.EscapedPath(), authorization: request.Header.Get("Authorization")})
		respond := stub.respond
		stub.mutex.Unlock()

		respond(writer, request)
	}))
	t.Cleanup(stub.server.Close)

	return stub
}

func (stub *imgproxyStub) answer(respond http.HandlerFunc) {
	stub.mutex.Lock()
	defer stub.mutex.Unlock()

	stub.respond = respond
}

func (stub *imgproxyStub) seen() []seen {
	stub.mutex.Lock()
	defer stub.mutex.Unlock()

	return append([]seen{}, stub.requests...)
}

func (stub *imgproxyStub) endpoint(t *testing.T) *imgproxy.Endpoint {
	t.Helper()

	endpoint, err := imgproxy.ParseConfig(imgproxy.Config{
		BaseURL: stub.server.URL,
		Key:     "736563726574",
		Salt:    "68656c6c6f",
		Secret:  imgproxySecret,
	})
	if err != nil {
		t.Fatalf("parse the imgproxy configuration: %v", err)
	}

	return &endpoint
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

// store is a Space Registry on its own migrated database.
type store struct {
	pool     *pgxpool.Pool
	queries  *queryLog
	key      []byte
	registry *registry.Postgres
}

func newStore(t *testing.T) *store {
	t.Helper()

	target := dbtest.NewURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := database.MigrateURL(ctx, target); err != nil {
		t.Fatalf("migrate the test database: %v", err)
	}
	config, err := pgxpool.ParseConfig(target)
	if err != nil {
		t.Fatal(err)
	}
	queries := &queryLog{}
	config.MaxConns = 4
	config.ConnConfig.Tracer = queries

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	opened := &store{pool: pool, queries: queries, key: key}
	opened.registry = opened.open(t, key)

	return opened
}

// open builds another registry on the store's database, under the given key.
func (opened *store) open(t *testing.T, key []byte) *registry.Postgres {
	t.Helper()

	built, err := registry.NewPostgres(opened.pool, registry.Options{EncryptionKey: key, Clock: clock.Fixed(fixedNow)})
	if err != nil {
		t.Fatalf("open the registry: %v", err)
	}
	t.Cleanup(built.Wait)

	return built
}

func (opened *store) create(t *testing.T, policy protocol.SpacePolicy, credentials ...registry.ResolverCredentialInput) {
	t.Helper()

	if _, err := opened.registry.CreateSpace(context.Background(), policy, credentials); err != nil {
		t.Fatalf("create Space %s: %v", policy.ID, err)
	}
}

// privatePolicy is the fixture Space of the located and master cases.
var privatePolicy = protocol.SpacePolicy{
	ID:                   "example-private",
	RouteClass:           protocol.RoutePrivate,
	Qualities:            []int{75},
	DefaultQuality:       75,
	AllowedSourceOrigins: []protocol.SourceOriginRule{{Origin: "https://sources.example.com", PathPrefix: "/private"}},
	Resolvers:            []protocol.Resolver{},
}

// publicPolicy is the fixture Space of the resolver cases: one template and one s3 resolver.
var publicPolicy = protocol.SpacePolicy{
	ID:             "example-public",
	RouteClass:     protocol.RoutePublic,
	Qualities:      []int{75},
	DefaultQuality: 75,
	AllowedSourceOrigins: []protocol.SourceOriginRule{
		{Origin: "https://example-project.ufs.sh", PathPrefix: "/f"},
		{Origin: "https://objects.example.test", PathPrefix: "/example-bucket"},
	},
	Resolvers: []protocol.Resolver{
		{
			ID:   "ut",
			Type: protocol.ResolverTemplate,
			URL:  "https://{project}.ufs.sh/f/{file}",
			Placeholders: []protocol.Placeholder{
				{Name: "project", Allowed: []string{"example-project"}},
				{Name: "file"},
			},
		},
		{
			ID:          "media",
			Type:        protocol.ResolverS3,
			Endpoint:    "https://objects.example.test",
			Region:      "auto",
			Bucket:      "example-bucket",
			PathStyle:   true,
			KeyTemplate: "originals/{key}",
		},
	},
}

var mediaCredential = registry.ResolverCredentialInput{ResolverID: "media", AccessKeyID: "AKIA", SecretAccessKey: "s"}

// masterStore presigns every key with one function and records the keys.
type masterStore struct {
	presign func(key string) (string, error)

	mutex sync.Mutex
	keys  []string
}

func (store *masterStore) PresignGet(key string) (string, error) {
	store.mutex.Lock()
	store.keys = append(store.keys, key)
	store.mutex.Unlock()

	return store.presign(key)
}

func (store *masterStore) asked() []string {
	store.mutex.Lock()
	defer store.mutex.Unlock()

	return append([]string{}, store.keys...)
}

func mastersAt(locator string) *masterStore {
	return &masterStore{presign: func(string) (string, error) { return locator, nil }}
}

// presignRecorder is the s3 presigner of the resolver cases: it answers with
// a locator under the fixture bucket and records what it was asked to sign.
type presignRecorder struct {
	mutex sync.Mutex
	calls []string
}

func (recorder *presignRecorder) presign(_ protocol.Resolver, _ registry.ResolverCredential, key string, lifetime time.Duration, _ time.Time) (string, error) {
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()

	recorder.calls = append(recorder.calls, key+" "+lifetime.String())

	return "https://objects.example.test/example-bucket/" + key + "?X-Amz-Signature=sealed", nil
}

func (recorder *presignRecorder) asked() []string {
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()

	return append([]string{}, recorder.calls...)
}

// credentialRegistry reads every resolver credential as one outcome, as a
// corrupt or missing row would.
type credentialRegistry struct {
	registry.Registry
	credential registry.CredentialRead
}

func (wrapped credentialRegistry) ActiveResolverRead(ctx context.Context, spaceID string, resolverID string) (*registry.ResolverRead, error) {
	read, err := wrapped.Registry.ActiveResolverRead(ctx, spaceID, resolverID)
	if err != nil || read == nil {
		return read, err
	}

	return &registry.ResolverRead{Policy: read.Policy, Credential: wrapped.credential}, nil
}

var errRegistryDown = errors.New("the registry is down")

// downRegistry fails every policy read, as an unreachable database would.
type downRegistry struct{ registry.Registry }

func (downRegistry) ActiveSpacePolicy(context.Context, string) (*protocol.SpacePolicy, error) {
	return nil, errRegistryDown
}

func (downRegistry) ActiveResolverRead(context.Context, string, string) (*registry.ResolverRead, error) {
	return nil, errRegistryDown
}

// app is the optimize routes on a router, in front of an imgproxy stub.
type app struct {
	router   *control.Router
	logger   *recordingLogger
	imgproxy *imgproxyStub
}

// newApp registers the routes with the origin token, the stub's imgproxy
// configuration, the real imgproxy transport, and a fixed clock; configure
// adjusts the runtime before it is registered.
func newApp(t *testing.T, configure func(runtime *optimize.Runtime)) *app {
	t.Helper()

	logger := &recordingLogger{}
	stub := newImgproxy(t)
	transport := imgproxy.NewTransport(0)
	t.Cleanup(transport.Close)

	runtime := optimize.Runtime{
		Logger:          logger,
		Now:             clock.Fixed(fixedNow),
		OriginAuthToken: func() string { return originToken },
		Imgproxy:        stub.endpoint(t),
		ImgproxyFetch:   transport.Fetch,
	}
	if configure != nil {
		configure(&runtime)
	}

	router := control.NewRouter(logger)
	optimize.Register(router, runtime)

	return &app{router: router, logger: logger, imgproxy: stub}
}

// call is one request to the app.
type call struct {
	path string
	body string
	// authorization is the whole header; "" sends none.
	authorization string
	contentType   string
}

func authorized(path string, body string) call {
	return call{path: path, body: body, authorization: "Bearer " + originToken, contentType: "application/json"}
}

func (served *app) send(t *testing.T, request call) *httptest.ResponseRecorder {
	t.Helper()

	outgoing := httptest.NewRequest(http.MethodPost, "http://shutter.test"+request.path, strings.NewReader(request.body))
	if request.contentType != "" {
		outgoing.Header.Set("Content-Type", request.contentType)
	}
	if request.authorization != "" {
		outgoing.Header.Set("Authorization", request.authorization)
	}

	recorder := httptest.NewRecorder()
	served.router.ServeHTTP(recorder, outgoing)

	return recorder
}

// routeEvents are the events the routes emitted themselves: everything but the
// router's one completion event per request.
func (served *app) routeEvents() []emitted {
	own := []emitted{}
	for _, entry := range served.logger.all() {
		if entry.event.Event != "control.http.completed" {
			own = append(own, entry)
		}
	}

	return own
}

func expectFailure(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()

	if response.Code != status {
		t.Fatalf("status = %d, want %d (body %s)", response.Code, status, response.Body.String())
	}
	if want := `{"error":{"code":"` + code + `"}}`; response.Body.String() != want {
		t.Fatalf("body = %s, want %s", response.Body.String(), want)
	}
	if got := response.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("cache-control = %q", got)
	}
	if got := response.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("content-type = %q", got)
	}
	if response.Header().Get("X-Request-Id") == "" {
		t.Fatal("the response carries no request ID")
	}
}

// resolverService resolves against the registry with the recording presigner.
func resolverService(credentials resolvers.CredentialReader, recorder *presignRecorder) resolvers.Service {
	return resolvers.New(credentials, recorder.presign)
}

// resolversWith resolves against the registry with any presign function.
func resolversWith(credentials resolvers.CredentialReader, presign resolvers.Presign) resolvers.Service {
	return resolvers.New(credentials, presign)
}
