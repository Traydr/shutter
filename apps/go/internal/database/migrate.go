package database

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"path"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// The schema is the goose migrations in this directory, applied in order of
// their numeric prefix and recorded in goose_db_version. A schema change is a
// new file here. There are no down migrations: a mistake is fixed by the next file.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// migrate applies every migration the database has not recorded and returns
// one line for each. It holds a Postgres advisory lock while it works, so two
// deploys migrating at once take turns.
func migrate(ctx context.Context, db *sql.DB) ([]string, error) {
	files, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return nil, err
	}
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return nil, err
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files, goose.WithSessionLocker(locker))
	if err != nil {
		return nil, err
	}

	results, err := provider.Up(ctx)
	if err != nil {
		return nil, err
	}
	done := make([]string, len(results))
	for index, result := range results {
		done[index] = "applied " + path.Base(result.Source.Path)
	}

	return done, nil
}

// MigrateURL connects, brings the schema up to date, and disconnects. It is
// safe to run on every deploy. It returns one line for each migration it
// applied, which is none when the schema was already current.
func MigrateURL(ctx context.Context, connectionString string) ([]string, error) {
	config, err := pgx.ParseConfig(connectionString)
	if err != nil {
		return nil, ErrInvalidURL
	}

	db := stdlib.OpenDB(*config)
	defer func() { _ = db.Close() }()

	if err := db.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("connect to the database: %w", err)
	}

	return migrate(ctx, db)
}
