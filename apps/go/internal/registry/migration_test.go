package registry

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shutter/internal/clock"
	"shutter/internal/protocol"
)

// migrationStatements reads one migration by its numeric prefix from the
// directory the migrator embeds.
func migrationStatements(t *testing.T, prefix string) []string {
	t.Helper()

	files, err := filepath.Glob("../database/migrations/" + prefix + "_*.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("migration %s: found %d files (%v)", prefix, len(files), err)
	}
	content, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}

	statements := []string{}
	for _, statement := range strings.Split(string(content), "--> statement-breakpoint") {
		if strings.TrimSpace(statement) != "" {
			statements = append(statements, statement)
		}
	}

	return statements
}

// applyMigration sends one migration's statements as Drizzle does: in order,
// each as a simple query.
func applyMigration(ctx context.Context, pool *pgxpool.Pool, statements []string) error {
	for _, statement := range statements {
		if _, err := pool.Exec(ctx, statement, pgx.QueryExecModeSimpleProtocol); err != nil {
			return err
		}
	}

	return nil
}

// newLegacyPool opens a database migrated through 0002, the schema that still
// had UploadThing resolvers.
func newLegacyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	pool, _ := newRecordedPool(t, func(context.Context, string) error { return nil })
	for _, prefix := range []string{"0000", "0001", "0002"} {
		if err := applyMigration(context.Background(), pool, migrationStatements(t, prefix)); err != nil {
			t.Fatalf("migration %s: %v", prefix, err)
		}
	}

	return pool
}

// insertLegacySpace writes a Space with one UploadThing resolver, as the
// schema before migration 0003 stored it.
func insertLegacySpace(t *testing.T, pool *pgxpool.Pool, spaceID string, origins [][2]string, resolverID string, projects []string) int32 {
	t.Helper()
	ctx := context.Background()

	var recordID int32
	if err := pool.QueryRow(ctx,
		`insert into spaces (space_id, route_class, status, qualities, default_quality)
		 values ($1, 'public', 'active', array[75], 75) returning id`, spaceID).Scan(&recordID); err != nil {
		t.Fatal(err)
	}
	for _, origin := range origins {
		if _, err := pool.Exec(ctx,
			`insert into space_source_origins (space_id, origin, path_prefix) values ($1, $2, $3)`,
			recordID, origin[0], origin[1]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx,
		`insert into space_resolvers (space_id, resolver_id, resolver_type, allowed_project_ids)
		 values ($1, $2, 'uploadthing', $3)`, recordID, resolverID, projects); err != nil {
		t.Fatal(err)
	}

	return recordID
}

// Migration 0003 rewrites every retired UploadThing row into a template and
// adds the origins that template needs, so a Space that parsed before the
// migration still parses after it (ADR 0025).
func TestMigration0003TurnsUploadThingRowsIntoTemplates(t *testing.T) {
	ctx := context.Background()
	pool := newLegacyPool(t)

	if _, err := pool.Exec(ctx, `update space_registry_metadata set generation = 4 where id = 1`); err != nil {
		t.Fatal(err)
	}
	recordID := insertLegacySpace(t, pool, "legacy",
		[][2]string{{"https://sources.example.com", "/media"}, {"https://already.ufs.sh", "/"}},
		"uploadthing", []string{"project_one", "Already", "already"})
	if err := applyMigration(ctx, pool, migrationStatements(t, "0003")); err != nil {
		t.Fatal(err)
	}

	registry, err := NewPostgres(pool, Options{EncryptionKey: randomKey(t), Clock: clock.Fixed(fixedNow)})
	if err != nil {
		t.Fatal(err)
	}
	record := must[*SpaceRecord](t)(registry.Space(ctx, "legacy"))
	if record == nil {
		t.Fatal("the legacy Space did not read back")
	}

	// The uploadthing row is a template carrying the project allowlist.
	expectSame(t, record.Policy.Resolvers, []protocol.Resolver{
		template("uploadthing", "https://{project}.ufs.sh/f/{file}",
			protocol.Placeholder{Name: "project", Allowed: []string{"project_one", "Already", "already"}},
			protocol.Placeholder{Name: "file"}),
	})
	// Each project the allowlist did not already cover gained its ufs.sh origin.
	expectSame(t, record.Policy.AllowedSourceOrigins, []protocol.SourceOriginRule{
		rule("https://sources.example.com", "/media"),
		rule("https://already.ufs.sh", ""),
		rule("https://project_one.ufs.sh", "/f"),
	})
	// One generation bump, so the change reaches the Edge.
	if generation := must[Generation](t)(registry.Generation(ctx)); generation.Generation != 5 {
		t.Fatalf("generation %d, want 5", generation.Generation)
	}

	// The retired column is gone and the new ones are constrained.
	rows, err := pool.Query(ctx, `select column_name::text from information_schema.columns where table_name = 'space_resolvers'`)
	if err != nil {
		t.Fatal(err)
	}
	names := must[[]string](t)(pgx.CollectRows(rows, pgx.RowTo[string]))
	if slices.Contains(names, "allowed_project_ids") {
		t.Fatal("allowed_project_ids survived the migration")
	}
	for _, column := range []string{"config", "credential_access_key_id", "sealed_credential"} {
		if !slices.Contains(names, column) {
			t.Fatalf("space_resolvers has no %s column", column)
		}
	}
	_, err = pool.Exec(ctx,
		`insert into space_resolvers (space_id, resolver_id, resolver_type, config) values ($1, 'bucket', 's3', '{}'::jsonb)`, recordID)
	expectSQLState(t, err, "23514")
}

func TestMigration0003RefusesRowsItCannotCarryOver(t *testing.T) {
	cases := []struct {
		name    string
		origins [][2]string
		project string
		message string
	}{
		{
			name:    "a project id that cannot become a hostname label",
			origins: [][2]string{{"https://sources.example.com", "/"}},
			project: strings.Repeat("p", 64),
			message: "longer than 63 characters",
		},
		{
			name:    "a narrower origin rule for a project host",
			origins: [][2]string{{"https://narrow.ufs.sh", "/f/approved"}},
			project: "narrow",
			message: "narrower than /f",
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			pool := newLegacyPool(t)
			insertLegacySpace(t, pool, "refused", test.origins, "ut", []string{test.project})

			err := applyMigration(context.Background(), pool, migrationStatements(t, "0003"))
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("got %v, want a refusal mentioning %q", err, test.message)
			}
		})
	}
}
