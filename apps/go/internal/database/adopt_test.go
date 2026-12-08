package database_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"shutter/internal/database"
	"shutter/internal/database/dbtest"
)

// drizzleRecorded are the created_at values Drizzle's journal gave the six
// migrations in testdata/drizzle, in file order.
var drizzleRecorded = []int64{
	1783753274232,
	1786441529758,
	1786689417333,
	1788948049646,
	1788989891777,
	1792015106841,
}

// newDrizzleDatabase builds a database the way the Drizzle migrator did: the
// six migration files, one statement at a time, and a row for each in
// drizzle.__drizzle_migrations.
func newDrizzleDatabase(t *testing.T, recorded []int64) (string, *pgx.Conn) {
	t.Helper()

	target := dbtest.NewURL(t)
	ctx := context.Background()
	connection, err := pgx.Connect(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close(context.Background()) })

	files, err := filepath.Glob("testdata/drizzle/*.sql")
	if err != nil || len(files) != len(drizzleRecorded) {
		t.Fatalf("found %d Drizzle migrations (%v)", len(files), err)
	}
	slices.Sort(files)

	statements := []string{
		`create schema drizzle`,
		`create table drizzle.__drizzle_migrations (id serial primary key, hash text not null, created_at bigint)`,
	}
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		statements = append(statements, strings.Split(string(content), "--> statement-breakpoint")...)
	}
	for _, createdAt := range recorded {
		statements = append(statements, fmt.Sprintf(
			`insert into drizzle.__drizzle_migrations (hash, created_at) values ('recorded', %d)`, createdAt))
	}
	for _, statement := range statements {
		if _, err := connection.Exec(ctx, statement, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("build the Drizzle database: %v", err)
		}
	}

	return target, connection
}

// describeSchema lists everything in the database that a migration can create:
// schemas, columns in order, constraints, indexes, triggers, functions,
// sequences, the rows a migration seeds, and what goose has recorded.
func describeSchema(t *testing.T, connection *pgx.Conn) []string {
	t.Helper()

	queries := []string{
		`select 'schema', nspname::text from pg_namespace
		 where nspname !~ '^pg_' and nspname <> 'information_schema' order by 2`,
		`select 'column', table_name::text, column_name::text, data_type::text, udt_name::text, is_nullable::text,
		        coalesce(column_default, '')::text, is_identity::text, coalesce(identity_generation, '')::text
		 from information_schema.columns where table_schema = 'public' order by table_name, ordinal_position`,
		`select 'constraint', conrelid::regclass::text, conname::text, pg_get_constraintdef(oid)
		 from pg_constraint where connamespace = 'public'::regnamespace order by 2, 3`,
		`select 'index', indexname::text, indexdef from pg_indexes where schemaname = 'public' order by 2`,
		`select 'trigger', tgrelid::regclass::text, tgname::text, pg_get_triggerdef(oid)
		 from pg_trigger where not tgisinternal order by 2, 3`,
		`select 'function', proname::text, pg_get_functiondef(oid)
		 from pg_proc where pronamespace = 'public'::regnamespace order by 2`,
		`select 'sequence', sequencename::text, data_type::text, start_value, min_value, max_value, increment_by, cycle, cache_size
		 from pg_sequences where schemaname = 'public' order by 2`,
		`select 'registry metadata', id, generation from space_registry_metadata order by 2`,
		`select 'goose', version_id, is_applied from goose_db_version order by 2`,
	}

	described := []string{}
	for _, query := range queries {
		rows, err := connection.Query(context.Background(), query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values, err := rows.Values()
			if err != nil {
				t.Fatal(err)
			}
			described = append(described, fmt.Sprintf("%v", values))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}

	return described
}

func TestMigrateAdoptsADatabaseDrizzleMigratedAndLeavesItLikeANewOne(t *testing.T) {
	ctx := context.Background()
	adopted, connection := newDrizzleDatabase(t, drizzleRecorded)

	// What the database holds must survive: a Space and its origin rule.
	if _, err := connection.Exec(ctx, `
		with space as (
			insert into spaces (space_id, route_class, qualities, default_quality)
			values ('kept', 'public', '{80}', 80) returning id
		)
		insert into space_source_origins (space_id, origin, path_prefix)
		select id, 'https://media.example', '/' from space`); err != nil {
		t.Fatal(err)
	}

	done, err := database.MigrateURL(ctx, adopted)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if !slices.Equal(done, []string{"adopted the schema Drizzle migrated as the baseline and dropped the drizzle schema"}) {
		t.Fatalf("the adoption reported %q", done)
	}
	again, err := database.MigrateURL(ctx, adopted)
	if err != nil || len(again) != 0 {
		t.Fatalf("the next run reported %q, %v", again, err)
	}

	var spaces, origins int
	if err := connection.QueryRow(ctx,
		`select (select count(*) from spaces where space_id = 'kept'), (select count(*) from space_source_origins)`,
	).Scan(&spaces, &origins); err != nil {
		t.Fatal(err)
	}
	if spaces != 1 || origins != 1 {
		t.Fatalf("after the adoption there are %d Spaces and %d origin rules", spaces, origins)
	}

	built := dbtest.NewURL(t)
	if _, err := database.MigrateURL(ctx, built); err != nil {
		t.Fatalf("migrate a new database: %v", err)
	}
	fresh, err := pgx.Connect(ctx, built)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fresh.Close(ctx) }()

	want := describeSchema(t, fresh)
	got := describeSchema(t, connection)
	if len(want) < 100 {
		t.Fatalf("the description of a new database has only %d lines", len(want))
	}
	if !slices.Equal(got, want) {
		for _, line := range got {
			if !slices.Contains(want, line) {
				t.Errorf("only in the adopted database: %s", line)
			}
		}
		for _, line := range want {
			if !slices.Contains(got, line) {
				t.Errorf("only in the new database: %s", line)
			}
		}
		t.Fatal("the adopted database and a new one differ (or differ only in order)")
	}
}

// A release from before the adoption, started against an adopted database,
// creates an empty Drizzle table and then fails. The next migrate must not
// take that table for a schema to adopt.
func TestMigrateIgnoresAnEmptyDrizzleTableLeftBesideTheBaseline(t *testing.T) {
	ctx := context.Background()
	target, connection := newDrizzleDatabase(t, drizzleRecorded)
	if _, err := database.MigrateURL(ctx, target); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	for _, statement := range []string{
		`create schema drizzle`,
		`create table drizzle.__drizzle_migrations (id serial primary key, hash text not null, created_at bigint)`,
	} {
		if _, err := connection.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}

	done, err := database.MigrateURL(ctx, target)
	if err != nil || len(done) != 0 {
		t.Fatalf("migrate beside the stray table reported %q, %v", done, err)
	}
}

func TestMigrateRefusesADrizzleRecordThatIsNotTheSixMigrations(t *testing.T) {
	ctx := context.Background()
	target, connection := newDrizzleDatabase(t, drizzleRecorded[:5])

	_, err := database.MigrateURL(ctx, target)
	if err == nil || !strings.Contains(err.Error(), "drizzle recorded 5 migrations and they are not the six the baseline replaces") {
		t.Fatalf("MigrateURL returned %v", err)
	}

	// Nothing was adopted: the Drizzle record is still there and goose has no baseline.
	var recorded int
	var baseline bool
	if err := connection.QueryRow(ctx, `
		select (select count(*) from drizzle.__drizzle_migrations),
		       exists (select 1 from goose_db_version where version_id = 1)`,
	).Scan(&recorded, &baseline); err != nil {
		t.Fatal(err)
	}
	if recorded != 5 || baseline {
		t.Fatalf("after the refusal: %d Drizzle rows, baseline recorded %v", recorded, baseline)
	}
}
