package database_test

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"shutter/internal/database"
	"shutter/internal/database/dbtest"
)

func TestMigrateBuildsTheSchemaOnceAndRecordsItWithGoose(t *testing.T) {
	target := dbtest.NewURL(t)
	ctx := context.Background()

	first, err := database.MigrateURL(ctx, target)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if !slices.Equal(first, []string{"applied 00001_baseline.sql"}) {
		t.Fatalf("the first run reported %q", first)
	}
	second, err := database.MigrateURL(ctx, target)
	if err != nil {
		t.Fatalf("migrate again: %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("the second run reported %q", second)
	}

	connection, err := pgx.Connect(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close(ctx) }()

	var version int64
	if err := connection.QueryRow(ctx,
		`select max(version_id) from goose_db_version where is_applied`,
	).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Fatalf("goose recorded version %d", version)
	}

	var generation int
	if err := connection.QueryRow(ctx, `select generation from space_registry_metadata where id = 1`).Scan(&generation); err != nil {
		t.Fatalf("the registry metadata row: %v", err)
	}
	if generation != 0 {
		t.Fatalf("a new registry starts at generation %d", generation)
	}
}

func TestMigrateRefusesAURLThatIsNotOne(t *testing.T) {
	if _, err := database.MigrateURL(context.Background(), "postgres://%zz"); err != database.ErrInvalidURL {
		t.Fatalf("MigrateURL returned %v", err)
	}
}

func TestTransactRollsBackWhenWorkFails(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	failure := context.Canceled
	err := database.Transact(ctx, pool, database.ReadWrite, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `create table scratch (id int)`); err != nil {
			return err
		}

		return failure
	})
	if err != failure {
		t.Fatalf("Transact returned %v", err)
	}

	var exists bool
	if err := pool.QueryRow(ctx, `select to_regclass('public.scratch') is not null`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("the failed transaction's table survived")
	}
}
