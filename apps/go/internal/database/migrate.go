package database

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The migrations are the Drizzle migrations of apps/control, copied byte for
// byte, and Migrate records them in the table Drizzle's migrator uses, the same
// way it does. A database migrated by either implementation is current for the
// other, so Control can be rolled back to the Node service without a schema step.
//
//go:embed migrations/*.sql migrations/meta/_journal.json
var migrationFiles embed.FS

const statementBreakpoint = "--> statement-breakpoint"

type journal struct {
	Entries []struct {
		Tag  string `json:"tag"`
		When int64  `json:"when"`
	} `json:"entries"`
}

type migration struct {
	tag        string
	statements []string
	// hash is the SHA-256 of the file, which is what Drizzle stores.
	hash string
	// folderMillis is the journal timestamp; a migration is applied when it is
	// newer than the newest one recorded.
	folderMillis int64
}

func readMigrations() ([]migration, error) {
	encoded, err := migrationFiles.ReadFile("migrations/meta/_journal.json")
	if err != nil {
		return nil, err
	}

	var parsed journal
	if err := json.Unmarshal(encoded, &parsed); err != nil {
		return nil, fmt.Errorf("read the migration journal: %w", err)
	}

	migrations := make([]migration, 0, len(parsed.Entries))
	for _, entry := range parsed.Entries {
		content, err := migrationFiles.ReadFile("migrations/" + entry.Tag + ".sql")
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", entry.Tag, err)
		}

		digest := sha256.Sum256(content)
		migrations = append(migrations, migration{
			tag:          entry.Tag,
			statements:   strings.Split(string(content), statementBreakpoint),
			hash:         hex.EncodeToString(digest[:]),
			folderMillis: entry.When,
		})
	}

	return migrations, nil
}

// Migrate applies every migration newer than the newest one recorded, in one
// transaction, and records each. It is safe to run on every deploy.
func Migrate(ctx context.Context, connection *pgx.Conn) error {
	migrations, err := readMigrations()
	if err != nil {
		return err
	}

	// Migration files hold several statements in one chunk and DO blocks, which
	// only the simple protocol runs as written.
	const simple = pgx.QueryExecModeSimpleProtocol

	if _, err := connection.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS "drizzle"`, simple); err != nil {
		return err
	}
	if _, err := connection.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS "drizzle"."__drizzle_migrations" (
			id SERIAL PRIMARY KEY,
			hash text NOT NULL,
			created_at bigint
		)`, simple); err != nil {
		return err
	}

	var newest *int64
	err = connection.QueryRow(ctx,
		`select created_at from "drizzle"."__drizzle_migrations" order by created_at desc limit 1`,
	).Scan(&newest)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	tx, err := connection.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	for _, pending := range migrations {
		if newest != nil && *newest >= pending.folderMillis {
			continue
		}
		for _, statement := range pending.statements {
			if _, err := tx.Exec(ctx, statement, simple); err != nil {
				return fmt.Errorf("apply migration %s: %w", pending.tag, err)
			}
		}
		if _, err := tx.Exec(ctx,
			`insert into "drizzle"."__drizzle_migrations" ("hash", "created_at") values ($1, $2)`,
			pending.hash, pending.folderMillis,
		); err != nil {
			return fmt.Errorf("record migration %s: %w", pending.tag, err)
		}
	}

	return tx.Commit(ctx)
}

// MigrateURL connects with one connection, migrates, and disconnects.
func MigrateURL(ctx context.Context, connectionString string) error {
	config, err := pgx.ParseConfig(connectionString)
	if err != nil {
		return ErrInvalidURL
	}

	connection, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return fmt.Errorf("connect to the database: %w", err)
	}
	defer func() { _ = connection.Close(context.WithoutCancel(ctx)) }()

	return Migrate(ctx, connection)
}
