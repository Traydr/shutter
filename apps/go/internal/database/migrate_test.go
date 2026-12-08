package database_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"shutter/internal/database"
	"shutter/internal/database/dbtest"
)

func TestMigrateRecordsEveryMigrationOnceLikeDrizzle(t *testing.T) {
	target := dbtest.NewURL(t)
	ctx := context.Background()

	for range 2 {
		if err := database.MigrateURL(ctx, target); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}

	connection, err := pgx.Connect(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close(ctx) }()

	var recorded int
	var newest int64
	if err := connection.QueryRow(ctx,
		`select count(*), max(created_at) from "drizzle"."__drizzle_migrations"`,
	).Scan(&recorded, &newest); err != nil {
		t.Fatal(err)
	}
	if recorded != 6 || newest != 1792015106841 {
		t.Fatalf("recorded %d migrations, newest %d", recorded, newest)
	}

	var tables int
	if err := connection.QueryRow(ctx,
		`select count(*) from information_schema.tables where table_schema = 'public' and table_name in ('preview_jobs', 'spaces')`,
	).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 2 {
		t.Fatalf("found %d of the expected tables", tables)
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
