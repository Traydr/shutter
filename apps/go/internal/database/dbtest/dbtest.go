// Package dbtest gives a test its own migrated Postgres database.
package dbtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shutter/internal/database"
)

// URLVariable names the environment variable holding the URL of a server the
// tests may create databases on. `pnpm test:go` sets it.
const URLVariable = "SHUTTER_TEST_DATABASE_URL"

// RequireVariable, when set, turns a missing server into a failure instead of a skip.
const RequireVariable = "SHUTTER_REQUIRE_DATABASE"

func serverURL(t testing.TB) string {
	t.Helper()

	server := os.Getenv(URLVariable)
	if server == "" {
		if os.Getenv(RequireVariable) != "" {
			t.Fatalf("%s is not set", URLVariable)
		}
		t.Skipf("%s is not set; skipping a test that needs Postgres", URLVariable)
	}

	return server
}

// NewURL creates an empty database, without migrations, and returns its
// connection string. The database is dropped when the test ends.
func NewURL(t testing.TB) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	server := serverURL(t)
	config, err := pgx.ParseConfig(server)
	if err != nil {
		t.Fatalf("parse %s: %v", URLVariable, err)
	}
	admin, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect to the test server: %v", err)
	}
	defer func() { _ = admin.Close(context.Background()) }()

	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	name := "shutter_test_" + hex.EncodeToString(suffix)
	if _, err := admin.Exec(ctx, `create database "`+name+`"`); err != nil {
		t.Fatalf("create the test database: %v", err)
	}

	t.Cleanup(func() {
		cleanupContext, cancelCleanup := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelCleanup()

		dropper, err := pgx.ConnectConfig(cleanupContext, config)
		if err != nil {
			t.Errorf("connect to drop the test database: %v", err)

			return
		}
		defer func() { _ = dropper.Close(context.Background()) }()

		if _, err := dropper.Exec(cleanupContext, `drop database if exists "`+name+`" with (force)`); err != nil {
			t.Errorf("drop the test database: %v", err)
		}
	})

	target, err := url.Parse(server)
	if err != nil {
		t.Fatalf("parse %s: %v", URLVariable, err)
	}
	target.Path = "/" + name
	// A database named in the query would override the path, and the tests
	// would then write to it instead of the one created here.
	query := target.Query()
	query.Del("dbname")
	query.Del("database")
	target.RawQuery = query.Encode()

	return target.String()
}

// New creates a migrated database and returns a pool on it. The pool is closed
// and the database dropped when the test ends.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()

	target := NewURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := database.MigrateURL(ctx, target); err != nil {
		t.Fatalf("migrate the test database: %v", err)
	}

	pool, err := database.Open(ctx, target)
	if err != nil {
		t.Fatalf("open the test pool: %v", err)
	}
	// Registered after the drop, so it runs first.
	t.Cleanup(pool.Close)

	return pool
}
