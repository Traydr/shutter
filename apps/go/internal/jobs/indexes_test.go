package jobs

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"shutter/internal/database/dbtest"
	"shutter/internal/protocol"
)

// Migration 0005 replaced the full `(kind, status, next_attempt_at)` index with
// partial indexes over the rows still in flight, so the sweeps stop scanning a
// ledger that keeps every ready and failed job. This pins the statements this
// package actually sends to those indexes.
func TestEverySweepIsServedByAPartialIndex(t *testing.T) {
	pool := dbtest.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	// A grown ledger: almost every row settled, a small backlog in flight.
	if _, err := pool.Exec(ctx,
		`insert into preview_jobs
		  (space_id, source_id, kind, status, retry_deadline_at, next_attempt_at,
		   lease_expires_at, master_width, master_height, master_format, created_at)
		 select 'space', 'source-' || n, case when n % 2 = 0 then 'video' else 'pdf' end,
		   case when n <= 60 then 'pending' when n <= 80 then 'processing'
		        when n % 10 = 0 then 'failed' else 'ready' end,
		   $1::timestamptz + interval '1 hour',
		   case when n <= 60 then $1::timestamptz - (n || ' seconds')::interval end,
		   case when n > 60 and n <= 80 then $1::timestamptz + interval '10 minutes' end,
		   640, 480, 'webp', $1::timestamptz - (n || ' seconds')::interval
		 from generate_series(1, 40000) n`, now); err != nil {
		t.Fatalf("grow the ledger: %v", err)
	}
	if _, err := pool.Exec(ctx, `analyze preview_jobs`); err != nil {
		t.Fatal(err)
	}

	type index struct{ Name, Definition string }
	rows, err := pool.Query(ctx, `select indexname, indexdef from pg_indexes where tablename = 'preview_jobs' order by indexname`)
	if err != nil {
		t.Fatal(err)
	}
	indexes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[index])
	if err != nil {
		t.Fatal(err)
	}
	wantIndexes := []index{
		{"preview_jobs_pending_idx", "CREATE INDEX preview_jobs_pending_idx ON public.preview_jobs USING btree (kind, next_attempt_at) WHERE (status = 'pending'::text)"},
		{"preview_jobs_processing_idx", "CREATE INDEX preview_jobs_processing_idx ON public.preview_jobs USING btree (kind) WHERE (status = 'processing'::text)"},
		{"preview_jobs_space_id_source_id_kind_pk", "CREATE UNIQUE INDEX preview_jobs_space_id_source_id_kind_pk ON public.preview_jobs USING btree (space_id, source_id, kind)"},
	}
	if !reflect.DeepEqual(indexes, wantIndexes) {
		t.Fatalf("indexes = %+v", indexes)
	}

	video := string(protocol.KindVideo)
	sweeps := []struct {
		name      string
		sql       string
		arguments []any
		index     string
	}{
		{"expire pending", expirePendingSQL, []any{now}, "preview_jobs_pending_idx"},
		{"claim", claimSQL, []any{video, now, "token", now.Add(ProcessingLease)}, "preview_jobs_pending_idx"},
		{"earliest retry", nextAttemptSQL, []any{video, now}, "preview_jobs_pending_idx"},
		{"recover leases", recoverLeasesSQL, []any{now, MaxAttempts}, "preview_jobs_processing_idx"},
		{"runnable", runnableSQL, []any{now, 100}, "preview_jobs_pending_idx"},
	}
	for _, sweep := range sweeps {
		planRows, err := pool.Query(ctx, "explain "+sweep.sql, sweep.arguments...)
		if err != nil {
			t.Fatalf("%s: %v", sweep.name, err)
		}
		lines, err := pgx.CollectRows(planRows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("%s: %v", sweep.name, err)
		}

		plan := strings.Join(lines, "\n")
		if !strings.Contains(plan, sweep.index) {
			t.Errorf("%s does not use %s:\n%s", sweep.name, sweep.index, plan)
		}
		if strings.Contains(plan, "Seq Scan") {
			t.Errorf("%s scans the table:\n%s", sweep.name, plan)
		}
	}
}
