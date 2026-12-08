package database

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/pressly/goose/v3"
)

// This file exists for one deploy. Before goose, the schema was built by six
// Drizzle migrations recorded in drizzle.__drizzle_migrations. A database in
// that state already has everything the baseline creates, so it is adopted
// instead: goose records the baseline as applied and the Drizzle bookkeeping is
// dropped, in one transaction. Delete this file and its test once every
// database that was migrated by Drizzle has been deployed to once.

// baselineVersion is the version of migrations/00001_baseline.sql.
const baselineVersion = 1

// drizzleMigrations are the created_at values Drizzle recorded for the six
// migrations the baseline replaces, oldest first.
var drizzleMigrations = []int64{
	1783753274232,
	1786441529758,
	1786689417333,
	1788948049646,
	1788989891777,
	1792015106841,
}

// adoptDrizzle does nothing to a database Drizzle never migrated. It refuses a
// database whose Drizzle record is not exactly the six migrations, because the
// baseline would not describe it.
func adoptDrizzle(ctx context.Context, db *sql.DB) ([]string, error) {
	var migratedByDrizzle bool
	if err := db.QueryRowContext(ctx,
		`select to_regclass('drizzle.__drizzle_migrations') is not null`,
	).Scan(&migratedByDrizzle); err != nil {
		return nil, err
	}
	if !migratedByDrizzle {
		return nil, nil
	}

	baseline := goose.NewGoMigration(baselineVersion, &goose.GoFunc{RunTx: retireDrizzle}, nil)
	provider, err := newProvider(db, nil, goose.WithGoMigrations(baseline))
	if err != nil {
		return nil, err
	}
	results, err := provider.Up(ctx)
	if err != nil {
		return nil, fmt.Errorf("adopt the schema Drizzle migrated: %w", err)
	}
	// A database that already has the baseline was adopted before. A drizzle
	// table found beside it was left by a release older than this one failing
	// to migrate, and is not a record of anything.
	if len(results) == 0 {
		return nil, nil
	}

	return []string{"adopted the schema Drizzle migrated as the baseline and dropped the drizzle schema"}, nil
}

func retireDrizzle(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx,
		`select created_at from drizzle.__drizzle_migrations order by created_at`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	recorded := []int64{}
	for rows.Next() {
		var createdAt int64
		if err := rows.Scan(&createdAt); err != nil {
			return err
		}
		recorded = append(recorded, createdAt)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !slices.Equal(recorded, drizzleMigrations) {
		return fmt.Errorf("drizzle recorded %d migrations and they are not the six the baseline replaces", len(recorded))
	}

	_, err = tx.ExecContext(ctx, `drop schema drizzle cascade`)

	return err
}
