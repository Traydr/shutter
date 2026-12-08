package app

import (
	"context"
	"testing"
	"time"

	"shutter/internal/database"
	"shutter/internal/database/dbtest"
)

func TestTheDatabasePoolOpensSessionsWithTheServerSideTimeouts(t *testing.T) {
	ctx := context.Background()
	pool, err := database.Open(ctx, dbtest.NewURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var statement, idle string
	if err := pool.QueryRow(ctx,
		`select current_setting('statement_timeout'), current_setting('idle_in_transaction_session_timeout')`,
	).Scan(&statement, &idle); err != nil {
		t.Fatal(err)
	}
	if statement != "10s" || idle != "30s" {
		t.Errorf("statement_timeout %s, idle_in_transaction_session_timeout %s", statement, idle)
	}
	if limit := pool.Config().MaxConns; limit != 10 {
		t.Errorf("the pool allows %d connections", limit)
	}
}

func TestTheDatabasePoolReconnectsAfterAnIdleConnectionIsDropped(t *testing.T) {
	ctx := context.Background()
	target := dbtest.NewURL(t)
	pool, err := database.Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	admin, err := database.Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	// Every connection the pool holds is ended by the database, as a restart would.
	var before int
	if err := pool.QueryRow(ctx, `select pg_backend_pid()`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx,
		`select pg_terminate_backend(pid) from pg_stat_activity
     where datname = current_database() and pid <> pg_backend_pid() and application_name = ''`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `select pg_terminate_backend($1)`, before); err != nil {
		t.Fatal(err)
	}

	// The pool checks a connection that has been idle for a second before it
	// hands it out, finds it dead, and connects afresh: no request fails.
	time.Sleep(1100 * time.Millisecond)
	var after int
	if err := pool.QueryRow(ctx, `select pg_backend_pid()`).Scan(&after); err != nil {
		t.Fatalf("the first query after the drop failed: %v", err)
	}
	if after == before {
		t.Error("the query ran on the connection the database ended")
	}
}
