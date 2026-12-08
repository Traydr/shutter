// Package database is Control's Postgres access: the connection pool, one
// transaction helper, and the migration runner.
package database

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Pool limits. Two connections stay open so a quiet replica does not pay a TCP,
// startup, and SCRAM handshake on its next request, and extra ones live five
// minutes. The server ends any statement after ten seconds (registry reads take
// milliseconds; the longest legitimate wait is a submission queued behind a
// Source Purge's advisory lock) and any session left idle inside a transaction
// for thirty, so a stuck request cannot pin a connection.
const (
	maxConnections           = 10
	minConnections           = 2
	idleLifetime             = 5 * time.Minute
	keepAliveInterval        = 30 * time.Second
	statementTimeout         = "10000"
	idleInTransactionTimeout = "30000"
)

// AcquireTimeout is how long a request waits for a connection before it fails
// with a retryable error instead of hanging.
const AcquireTimeout = 3 * time.Second

// ErrInvalidURL reports a connection string pgx cannot read. It carries no
// detail, because the string holds a password.
var ErrInvalidURL = errors.New("the database URL is not a valid Postgres connection string")

// Open builds the pool. It opens no connection until the first query, so a
// database that is down at boot fails requests, not the process.
func Open(ctx context.Context, connectionString string) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(connectionString)
	if err != nil {
		return nil, ErrInvalidURL
	}

	config.MaxConns = maxConnections
	config.MinConns = minConnections
	config.MaxConnIdleTime = idleLifetime
	config.ConnConfig.ConnectTimeout = AcquireTimeout
	config.ConnConfig.DialFunc = (&net.Dialer{KeepAlive: keepAliveInterval}).DialContext
	config.ConnConfig.RuntimeParams["statement_timeout"] = statementTimeout
	config.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = idleInTransactionTimeout

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("open the database pool: %w", err)
	}

	return pool, nil
}

// Mode is a transaction's isolation and access mode.
type Mode int

const (
	// ReadWrite is a read-committed read-write transaction.
	ReadWrite Mode = iota
	// Snapshot is a repeatable-read read-only transaction: every statement in
	// it sees the database as of its first.
	Snapshot
)

// Queryer is what a statement runs against: the pool, or one transaction.
type Queryer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, arguments ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, arguments ...any) pgx.Row
}

// Transact runs work in one transaction and commits it when work returns nil.
// It waits at most AcquireTimeout for a connection. A failed rollback never
// replaces the error that caused it.
func Transact(ctx context.Context, pool *pgxpool.Pool, mode Mode, work func(tx pgx.Tx) error) error {
	acquireContext, cancel := context.WithTimeout(ctx, AcquireTimeout)
	connection, err := pool.Acquire(acquireContext)
	cancel()
	if err != nil {
		return fmt.Errorf("acquire a database connection: %w", err)
	}
	defer connection.Release()

	options := pgx.TxOptions{}
	if mode == Snapshot {
		options = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	}

	tx, err := connection.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	if err := work(tx); err != nil {
		// The request's context may be the reason work failed; the rollback
		// still has to reach the server so the connection goes back clean.
		rollbackContext, cancelRollback := context.WithTimeout(context.WithoutCancel(ctx), AcquireTimeout)
		defer cancelRollback()
		_ = tx.Rollback(rollbackContext)

		return err
	}

	return tx.Commit(ctx)
}
