package registry

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shutter/internal/clock"
	"shutter/internal/database"
	"shutter/internal/database/dbtest"
	"shutter/internal/protocol"
)

var fixedNow = time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)

// queryLog records every statement a pool sends, so a test can pin how many
// round trips an operation costs.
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

func (log *queryLog) sent() []string {
	log.mutex.Lock()
	defer log.mutex.Unlock()

	return append([]string{}, log.statements...)
}

// newRecordedPool opens a pool on its own database. migrate prepares the
// database before the pool connects; nil applies every migration.
func newRecordedPool(t *testing.T, migrate func(ctx context.Context, url string) error) (*pgxpool.Pool, *queryLog) {
	t.Helper()

	url := dbtest.NewURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if migrate == nil {
		migrate = database.MigrateURL
	}
	if err := migrate(ctx, url); err != nil {
		t.Fatalf("prepare the test database: %v", err)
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

// harness is one registry on its own database with a fixed clock.
type harness struct {
	t        *testing.T
	pool     *pgxpool.Pool
	queries  *queryLog
	key      []byte
	registry *Postgres
}

func randomKey(t *testing.T) []byte {
	t.Helper()

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}

	return key
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	pool, log := newRecordedPool(t, nil)
	test := &harness{t: t, pool: pool, queries: log, key: randomKey(t)}
	test.registry = test.open(Options{EncryptionKey: test.key, Clock: clock.Fixed(fixedNow)})

	return test
}

// open builds another registry on the harness's database.
func (test *harness) open(options Options) *Postgres {
	test.t.Helper()

	registry, err := NewPostgres(test.pool, options)
	if err != nil {
		test.t.Fatal(err)
	}
	// Runs before the pool closes, so no usage write is cut off.
	test.t.Cleanup(registry.Wait)

	return registry
}

func (test *harness) exec(statement string, arguments ...any) error {
	_, err := test.pool.Exec(context.Background(), statement, arguments...)

	return err
}

func must[T any](t *testing.T) func(value T, err error) T {
	t.Helper()

	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		return value
	}
}

func expectCode(t *testing.T, err error, code ErrorCode) {
	t.Helper()

	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("got error %v, want a registry error with code %s", err, code)
	}
}

func expectSQLState(t *testing.T, err error, state string) {
	t.Helper()

	var failure interface{ SQLState() string }
	if !errors.As(err, &failure) || failure.SQLState() != state {
		t.Fatalf("got error %v, want SQLSTATE %s", err, state)
	}
}

func encode(t *testing.T, value any) string {
	t.Helper()

	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}

	return string(encoded)
}

// expectSame compares two values as the JSON the protocol writes them as.
func expectSame(t *testing.T, got any, want any) {
	t.Helper()

	if encode(t, got) != encode(t, want) {
		t.Fatalf("got  %s\nwant %s", encode(t, got), encode(t, want))
	}
}

func rule(origin string, pathPrefix string) protocol.SourceOriginRule {
	return protocol.SourceOriginRule{Origin: origin, PathPrefix: pathPrefix}
}

func template(id string, url string, placeholders ...protocol.Placeholder) protocol.Resolver {
	return protocol.Resolver{ID: id, Type: protocol.ResolverTemplate, URL: url, Placeholders: placeholders}
}

func bucket(id string, keyTemplate string) protocol.Resolver {
	return protocol.Resolver{
		ID: id, Type: protocol.ResolverS3, Endpoint: "https://objects.example.test", Region: "auto",
		Bucket: "example-bucket", PathStyle: true, KeyTemplate: keyTemplate,
	}
}

func credential(resolverID string, accessKeyID string, secret string) ResolverCredentialInput {
	return ResolverCredentialInput{ResolverID: resolverID, AccessKeyID: accessKeyID, SecretAccessKey: secret}
}

func keyIDs(keys CapabilityKeys) []string {
	ids := []string{}
	for _, key := range keys {
		ids = append(ids, key.KeyID)
	}

	return ids
}

func sequentialKey() []byte {
	key := make([]byte, 32)
	for index := range key {
		key[index] = byte(index)
	}

	return key
}

// eventually polls until check passes, for the usage write that follows a response.
func eventually(t *testing.T, check func() bool) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatal("the condition did not hold within five seconds")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
