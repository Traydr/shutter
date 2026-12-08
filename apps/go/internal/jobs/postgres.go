package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"shutter/internal/database"
	"shutter/internal/protocol"
)

// masterFormat is the one format a Master Preview is stored in.
const masterFormat = "webp"

// jobColumns lists the columns every job read returns, in scan order.
var jobColumns = []string{
	"space_id", "source_id", "kind", "status", "source_capability",
	"execution_cycle", "attempt_number", "retry_deadline_at",
	"master_width", "master_height", "master_format", "failure_code",
}

func columnList(qualifier string) string {
	qualified := make([]string, len(jobColumns))
	for index, column := range jobColumns {
		qualified[index] = qualifier + column
	}

	return strings.Join(qualified, ", ")
}

// The statements are the ones the Node Control sends, so either implementation
// can run against the same ledger and the partial indexes of migration 0005
// serve both. Only the column lists are spelled out instead of `*`.
var (
	// A pending job past its deadline is over. For a capability job that is the
	// capability running out (source_expired, resubmit with a fresh one); a
	// resolver job has no capability, so its budget is simply exhausted.
	expirePendingSQL = `update preview_jobs set status = 'failed',
  failure_code = case when source_capability is null then 'attempts_exhausted' else 'source_expired' end,
  source_capability = null, next_attempt_at = null, updated_at = $1
 where status = 'pending' and retry_deadline_at <= $1`

	lockSourceSQL = `select pg_advisory_xact_lock(hashtextextended($1, 0))`

	insertSQL = `insert into preview_jobs
  (space_id, source_id, kind, status, source_capability, retry_deadline_at, next_attempt_at, updated_at)
 values ($1, $2, $3, 'pending', $4, $5, $6, $6)
 on conflict do nothing returning ` + columnList("")

	selectForUpdateSQL = `select ` + columnList("") + ` from preview_jobs
 where space_id = $1 and source_id = $2 and kind = $3 for update`

	reactivateSQL = `update preview_jobs set
  status = 'pending', source_capability = $4, execution_cycle = execution_cycle + 1,
  attempt_number = 0, retry_deadline_at = $5, next_attempt_at = $6,
  processing_token = null, lease_expires_at = null, heartbeat_at = null,
  failure_code = null, updated_at = $6
 where space_id = $1 and source_id = $2 and kind = $3 returning ` + columnList("")

	readSQL = `select ` + columnList("") + ` from preview_jobs
 where space_id = $1 and source_id = $2 and kind = $3`

	claimSQL = `with candidate as (
  select space_id, source_id, kind from preview_jobs
  where kind = $1 and status = 'pending' and retry_deadline_at > $2
    and (next_attempt_at is null or next_attempt_at <= $2)
  order by created_at for update skip locked limit 1
)
update preview_jobs jobs set status = 'processing', attempt_number = attempt_number + 1,
  processing_token = $3, lease_expires_at = $4, heartbeat_at = $2,
  next_attempt_at = null, updated_at = $2
from candidate
where jobs.space_id = candidate.space_id and jobs.source_id = candidate.source_id
  and jobs.kind = candidate.kind
returning ` + columnList("jobs.")

	heartbeatSQL = `update preview_jobs set heartbeat_at = $5, lease_expires_at = $6, updated_at = $5
 where space_id = $1 and source_id = $2 and kind = $3
   and status = 'processing' and processing_token = $4`

	completeSQL = `update preview_jobs set status = 'ready', source_capability = null,
  processing_token = null, lease_expires_at = null, heartbeat_at = null,
  master_key = $5, master_width = $6, master_height = $7, master_format = $8,
  object_etag = $9, failure_code = null, updated_at = $10
 where space_id = $1 and source_id = $2 and kind = $3
   and status = 'processing' and processing_token = $4`

	selectAttemptSQL = `select attempt_number, retry_deadline_at from preview_jobs
 where space_id = $1 and source_id = $2 and kind = $3
   and status = 'processing' and processing_token = $4 for update`

	scheduleRetrySQL = `update preview_jobs set status = 'pending', processing_token = null,
  lease_expires_at = null, heartbeat_at = null, next_attempt_at = $5, updated_at = $6
 where space_id = $1 and source_id = $2 and kind = $3 and processing_token = $4`

	failTerminallySQL = `update preview_jobs set status = 'failed', source_capability = null,
  processing_token = null, lease_expires_at = null, heartbeat_at = null,
  next_attempt_at = null, failure_code = $5, updated_at = $6
 where space_id = $1 and source_id = $2 and kind = $3 and processing_token = $4`

	releaseSQL = `update preview_jobs set status = 'pending', attempt_number = attempt_number - 1,
  processing_token = null, lease_expires_at = null, heartbeat_at = null,
  next_attempt_at = $5, updated_at = $6
 where space_id = $1 and source_id = $2 and kind = $3
   and status = 'processing' and processing_token = $4`

	recoverLeasesSQL = `update preview_jobs set status = case when attempt_number >= $2 then 'failed' else 'pending' end,
  source_capability = case when attempt_number >= $2 then null else source_capability end,
  processing_token = null, lease_expires_at = null, heartbeat_at = null,
  next_attempt_at = case when attempt_number >= $2 then null else $1 end,
  failure_code = case when attempt_number >= $2 then 'attempts_exhausted' else null end,
  updated_at = $1
 where status = 'processing' and lease_expires_at <= $1`

	runnableSQL = `select kind from preview_jobs
 where status = 'pending' and retry_deadline_at > $1
   and (next_attempt_at is null or next_attempt_at <= $1)
 order by retry_deadline_at, created_at
 limit $2`

	// With an index led by (kind, next_attempt_at) over pending rows, min() is
	// one index probe, cheap enough to re-read after every timed drain.
	nextAttemptSQL = `select min(next_attempt_at) as next_attempt_at from preview_jobs
 where kind = $1 and status = 'pending' and next_attempt_at > $2`

	sessionLockSQL   = `select pg_advisory_lock(hashtextextended($1, 0))`
	sessionUnlockSQL = `select pg_advisory_unlock(hashtextextended($1, 0))`

	invalidateSQL = `delete from preview_jobs where space_id = $1 and source_id = $2`
)

// SourceLockKey is the text a source's advisory lock hashes: the JSON array of
// the Space and Source ID exactly as JavaScript's JSON.stringify writes it, so
// this Control and the Node Control exclude each other on the same source. The
// escaping keeps a NUL out of the key and keeps two identity pairs from
// colliding on one text.
func SourceLockKey(spaceID string, sourceID string) string {
	var out strings.Builder
	out.WriteByte('[')
	writeJSONString(&out, spaceID)
	out.WriteByte(',')
	writeJSONString(&out, sourceID)
	out.WriteByte(']')

	return out.String()
}

// writeJSONString quotes text as JSON.stringify does: only `"`, `\`, and
// control characters are escaped, the latter in lowercase hex.
func writeJSONString(out *strings.Builder, text string) {
	const hexDigits = "0123456789abcdef"

	out.WriteByte('"')
	for _, character := range text {
		switch character {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if character < 0x20 {
				out.WriteString(`\u00`)
				out.WriteByte(hexDigits[character>>4])
				out.WriteByte(hexDigits[character&0x0f])
			} else {
				// Bytes that are not UTF-8 arrive here as U+FFFD, which is
				// what a JavaScript service would have decoded them to.
				out.WriteRune(character)
			}
		}
	}
	out.WriteByte('"')
}

// newProcessingToken is a random version 4 UUID, the token format the Node
// Control issues.
func newProcessingToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate a processing token: %w", err)
	}
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80

	encoded := hex.EncodeToString(raw[:])

	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32], nil
}

// Postgres is the Preview Job ledger in Postgres.
type Postgres struct {
	pool     *pgxpool.Pool
	newToken func() (string, error)
}

var _ Lifecycle = (*Postgres)(nil)

// Option configures a Postgres ledger.
type Option func(*Postgres)

// WithProcessingTokens replaces the processing-token generator, for tests that
// need to know the token a claim was given.
func WithProcessingTokens(generate func() string) Option {
	return func(ledger *Postgres) {
		ledger.newToken = func() (string, error) { return generate(), nil }
	}
}

// NewPostgres builds the ledger on a pool whose database has been migrated.
func NewPostgres(pool *pgxpool.Pool, options ...Option) *Postgres {
	ledger := &Postgres{pool: pool, newToken: newProcessingToken}
	for _, option := range options {
		option(ledger)
	}

	return ledger
}

// connection checks one connection out, waiting at most the pool's acquire
// timeout, for a statement that needs no transaction.
func (ledger *Postgres) connection(ctx context.Context) (*pgxpool.Conn, error) {
	acquireContext, cancel := context.WithTimeout(ctx, database.AcquireTimeout)
	defer cancel()

	connection, err := ledger.pool.Acquire(acquireContext)
	if err != nil {
		return nil, fmt.Errorf("acquire a database connection: %w", err)
	}

	return connection, nil
}

// exec runs one statement outside a transaction and reports the rows it changed.
func (ledger *Postgres) exec(ctx context.Context, sql string, arguments ...any) (int64, error) {
	connection, err := ledger.connection(ctx)
	if err != nil {
		return 0, err
	}
	defer connection.Release()

	tag, err := connection.Exec(ctx, sql, arguments...)
	if err != nil {
		return 0, err
	}

	return tag.RowsAffected(), nil
}

// record is a job row as the ledger reads it.
type record struct {
	identity         Identity
	status           Status
	sourceCapability *string
	executionCycle   int64
	attemptNumber    int64
	retryDeadlineAt  time.Time
	masterWidth      *int64
	masterHeight     *int64
	masterFormat     *string
	failureCode      *string
}

func scanRecord(row pgx.Row) (record, error) {
	var (
		scanned record
		kind    string
		status  string
	)
	err := row.Scan(
		&scanned.identity.SpaceID, &scanned.identity.SourceID, &kind, &status, &scanned.sourceCapability,
		&scanned.executionCycle, &scanned.attemptNumber, &scanned.retryDeadlineAt,
		&scanned.masterWidth, &scanned.masterHeight, &scanned.masterFormat, &scanned.failureCode,
	)
	if err != nil {
		return record{}, err
	}
	scanned.identity.Kind = protocol.PreviewKind(kind)
	scanned.status = Status(status)
	scanned.retryDeadlineAt = scanned.retryDeadlineAt.UTC()

	return scanned, nil
}

func (scanned record) view() View {
	view := View{
		Identity:       scanned.identity,
		Status:         scanned.status,
		ExecutionCycle: scanned.executionCycle,
		AttemptNumber:  scanned.attemptNumber,
	}

	switch scanned.status {
	case StatusFailed:
		view.FailureCode = protocol.FailureInternalInvariant
		if scanned.failureCode != nil {
			view.FailureCode = protocol.FailureCode(*scanned.failureCode)
		}
	case StatusReady:
		complete := scanned.masterWidth != nil && scanned.masterHeight != nil &&
			scanned.masterFormat != nil && *scanned.masterFormat == masterFormat
		if complete {
			view.Master = &MasterPreview{Width: *scanned.masterWidth, Height: *scanned.masterHeight}
		} else {
			view.FailureCode = protocol.FailureInternalInvariant
		}
	}

	return view
}

// optionalText is SQL NULL for the empty string.
func optionalText(value string) *string {
	if value == "" {
		return nil
	}

	return &value
}

func retryDeadline(submission Submission, now time.Time) time.Time {
	window := now.Add(RetryWindow)
	if submission.CapabilityExpiresAt != nil && submission.CapabilityExpiresAt.Before(window) {
		return *submission.CapabilityExpiresAt
	}

	return window
}

func lockSource(ctx context.Context, tx pgx.Tx, spaceID string, sourceID string) error {
	_, err := tx.Exec(ctx, lockSourceSQL, SourceLockKey(spaceID, sourceID))

	return err
}

// Submit creates the job, reports the one that exists, or starts a new
// execution cycle for a job that ran out of time or attempts.
func (ledger *Postgres) Submit(ctx context.Context, submission Submission, now time.Time) (SubmissionResult, error) {
	var result SubmissionResult
	err := database.Transact(ctx, ledger.pool, database.ReadWrite, func(tx pgx.Tx) error {
		if err := lockSource(ctx, tx, submission.SpaceID, submission.SourceID); err != nil {
			return err
		}

		deadline := retryDeadline(submission, now)
		capability := optionalText(submission.SourceCapability)
		kind := string(submission.Kind)

		inserted, err := scanRecord(tx.QueryRow(ctx, insertSQL,
			submission.SpaceID, submission.SourceID, kind, capability, deadline, now))
		if err == nil {
			result = SubmissionResult{Disposition: Created, Job: inserted.view()}

			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		current, err := scanRecord(tx.QueryRow(ctx, selectForUpdateSQL, submission.SpaceID, submission.SourceID, kind))
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("job disappeared during submission")
		}
		if err != nil {
			return err
		}

		restartable := current.status == StatusFailed && current.failureCode != nil &&
			(*current.failureCode == string(protocol.FailureSourceExpired) ||
				*current.failureCode == string(protocol.FailureAttemptsExhausted))
		if !restartable {
			result = SubmissionResult{Disposition: Existing, Job: current.view()}

			return nil
		}

		reactivated, err := scanRecord(tx.QueryRow(ctx, reactivateSQL,
			submission.SpaceID, submission.SourceID, kind, capability, deadline, now))
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("job disappeared during reactivation")
		}
		if err != nil {
			return err
		}
		result = SubmissionResult{Disposition: Reactivated, Job: reactivated.view()}

		return nil
	})
	if err != nil {
		return SubmissionResult{}, fmt.Errorf("submit a preview job: %w", err)
	}

	return result, nil
}

// Read returns the job, or nil when it does not exist.
func (ledger *Postgres) Read(ctx context.Context, identity Identity) (*View, error) {
	connection, err := ledger.connection(ctx)
	if err != nil {
		return nil, err
	}
	defer connection.Release()

	scanned, err := scanRecord(connection.QueryRow(ctx, readSQL, identity.SpaceID, identity.SourceID, string(identity.Kind)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read a preview job: %w", err)
	}

	view := scanned.view()

	return &view, nil
}

// Claim expires overdue pending jobs, then hands the oldest runnable job of
// the kind to the caller as a new attempt. It returns nil when none is runnable.
func (ledger *Postgres) Claim(ctx context.Context, kind protocol.PreviewKind, now time.Time) (*Claimed, error) {
	token, err := ledger.newToken()
	if err != nil {
		return nil, err
	}
	lease := now.Add(ProcessingLease)

	var claimed *Claimed
	err = database.Transact(ctx, ledger.pool, database.ReadWrite, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, expirePendingSQL, now); err != nil {
			return err
		}

		scanned, err := scanRecord(tx.QueryRow(ctx, claimSQL, string(kind), now, token, lease))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		claimed = &Claimed{
			Identity:        scanned.identity,
			ProcessingToken: token,
			ExecutionCycle:  scanned.executionCycle,
			AttemptNumber:   scanned.attemptNumber,
		}
		if scanned.sourceCapability != nil {
			claimed.SourceCapability = *scanned.sourceCapability
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("claim a preview job: %w", err)
	}

	return claimed, nil
}

// Heartbeat extends the attempt's lease. It reports false for a stale attempt.
func (ledger *Postgres) Heartbeat(ctx context.Context, identity Identity, processingToken string, now time.Time) (bool, error) {
	changed, err := ledger.exec(ctx, heartbeatSQL,
		identity.SpaceID, identity.SourceID, string(identity.Kind), processingToken, now, now.Add(ProcessingLease))
	if err != nil {
		return false, fmt.Errorf("record a heartbeat: %w", err)
	}

	return changed == 1, nil
}

// Complete marks the attempt's job ready with its Master Preview. It takes the
// source's lock, so it cannot land while a Source Purge holds the source, and
// reports false for a stale attempt.
func (ledger *Postgres) Complete(ctx context.Context, identity Identity, processingToken string, completion Completion, now time.Time) (bool, error) {
	accepted := false
	err := database.Transact(ctx, ledger.pool, database.ReadWrite, func(tx pgx.Tx) error {
		if err := lockSource(ctx, tx, identity.SpaceID, identity.SourceID); err != nil {
			return err
		}

		tag, err := tx.Exec(ctx, completeSQL,
			identity.SpaceID, identity.SourceID, string(identity.Kind), processingToken,
			completion.MasterKey, completion.Width, completion.Height, masterFormat, completion.ObjectETag, now)
		if err != nil {
			return err
		}
		accepted = tag.RowsAffected() == 1

		return nil
	})
	if err != nil {
		return false, fmt.Errorf("complete a preview job: %w", err)
	}

	return accepted, nil
}

// Fail settles a failed attempt: a retryable failure is scheduled again while
// attempts and time remain, and anything else ends the job.
func (ledger *Postgres) Fail(ctx context.Context, identity Identity, processingToken string, failure Failure, now time.Time) (FailureResult, error) {
	result := FailureResult{Outcome: FailureStale}
	err := database.Transact(ctx, ledger.pool, database.ReadWrite, func(tx pgx.Tx) error {
		key := []any{identity.SpaceID, identity.SourceID, string(identity.Kind), processingToken}

		var (
			attemptNumber int64
			deadline      time.Time
		)
		err := tx.QueryRow(ctx, selectAttemptSQL, key...).Scan(&attemptNumber, &deadline)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		hasDelay := attemptNumber >= 1 && attemptNumber <= int64(len(RetryDelays))
		if failure.Retryable && hasDelay && deadline.After(now) {
			nextAttempt := now.Add(RetryDelays[attemptNumber-1])
			if nextAttempt.Before(deadline) {
				if _, err := tx.Exec(ctx, scheduleRetrySQL, append(key, nextAttempt, now)...); err != nil {
					return err
				}
				result = FailureResult{Outcome: FailureRetryScheduled, NextAttemptAt: nextAttempt}

				return nil
			}
		}

		code := protocol.FailureAttemptsExhausted
		if !failure.Retryable {
			code = failure.Code
			if code == "" {
				code = protocol.FailureInternalInvariant
			}
		}
		if _, err := tx.Exec(ctx, failTerminallySQL, append(key, string(code), now)...); err != nil {
			return err
		}
		result = FailureResult{Outcome: FailureTerminal}

		return nil
	})
	if err != nil {
		return FailureResult{}, fmt.Errorf("fail a preview job: %w", err)
	}

	return result, nil
}

// Release hands a claimed job back as pending without spending its attempt.
func (ledger *Postgres) Release(ctx context.Context, identity Identity, processingToken string, now time.Time) (time.Time, bool, error) {
	nextAttemptAt := now.Add(ClaimReleaseDelay)
	changed, err := ledger.exec(ctx, releaseSQL,
		identity.SpaceID, identity.SourceID, string(identity.Kind), processingToken, nextAttemptAt, now)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("release a claim: %w", err)
	}
	if changed != 1 {
		return time.Time{}, false, nil
	}

	return nextAttemptAt, true, nil
}

// Maintain is the recovery sweep: it expires overdue pending jobs, returns
// jobs whose lease ran out to the queue (or fails them once their attempts are
// spent), and lists the kinds of up to limit runnable jobs, most urgent first.
func (ledger *Postgres) Maintain(ctx context.Context, now time.Time, limit int) (Maintenance, error) {
	result := Maintenance{RunnableKinds: []protocol.PreviewKind{}}
	err := database.Transact(ctx, ledger.pool, database.ReadWrite, func(tx pgx.Tx) error {
		expired, err := tx.Exec(ctx, expirePendingSQL, now)
		if err != nil {
			return err
		}
		recovered, err := tx.Exec(ctx, recoverLeasesSQL, now, MaxAttempts)
		if err != nil {
			return err
		}

		rows, err := tx.Query(ctx, runnableSQL, now, limit)
		if err != nil {
			return err
		}
		kinds, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}

		result.ExpiredPendingJobs = expired.RowsAffected()
		result.RecoveredLeases = recovered.RowsAffected()
		for _, kind := range kinds {
			result.RunnableKinds = append(result.RunnableKinds, protocol.PreviewKind(kind))
		}

		return nil
	})
	if err != nil {
		return Maintenance{}, fmt.Errorf("maintain the preview job ledger: %w", err)
	}

	return result, nil
}

// NextAttemptAt is the earliest retry later than after among the kind's
// pending jobs, or nil when there is none.
func (ledger *Postgres) NextAttemptAt(ctx context.Context, kind protocol.PreviewKind, after time.Time) (*time.Time, error) {
	connection, err := ledger.connection(ctx)
	if err != nil {
		return nil, err
	}
	defer connection.Release()

	var next *time.Time
	if err := connection.QueryRow(ctx, nextAttemptSQL, string(kind), after).Scan(&next); err != nil {
		return nil, fmt.Errorf("read the next retry: %w", err)
	}
	if next == nil {
		return nil, nil
	}

	utc := next.UTC()

	return &utc, nil
}

func deleteJobs(ctx context.Context, connection *pgxpool.Conn, source SourceIdentity) (int64, error) {
	tx, err := connection.Begin(ctx)
	if err != nil {
		return 0, err
	}

	var tag pgconn.CommandTag
	tag, err = tx.Exec(ctx, invalidateSQL, source.SpaceID, source.SourceID)
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		rollbackContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), database.AcquireTimeout)
		defer cancel()
		_ = tx.Rollback(rollbackContext)

		return 0, err
	}

	return tag.RowsAffected(), nil
}

// WithInvalidatedSource deletes every job of the source and then runs
// whileExclusive, all under the source's advisory lock. The lock is held by the
// session, not by a transaction: the deletion is committed before
// whileExclusive starts, so a cleanup that fails never resurrects the jobs,
// and a long cleanup does not sit idle inside a transaction. Until it returns,
// no submission or completion for the source can land.
func (ledger *Postgres) WithInvalidatedSource(ctx context.Context, source SourceIdentity, whileExclusive func(ctx context.Context) error) (invalidatedJobs int64, err error) {
	connection, err := ledger.connection(ctx)
	if err != nil {
		return 0, err
	}
	defer connection.Release()

	lockKey := SourceLockKey(source.SpaceID, source.SourceID)
	if _, err := connection.Exec(ctx, sessionLockSQL, lockKey); err != nil {
		return 0, fmt.Errorf("lock the source: %w", err)
	}
	defer func() {
		// The caller's context may be over; the unlock still has to reach the
		// server, or the pooled session would keep the source locked.
		unlockContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), database.AcquireTimeout)
		defer cancel()

		if _, unlockErr := connection.Exec(unlockContext, sessionUnlockSQL, lockKey); unlockErr != nil {
			// Closing the session is the one remaining way to drop its lock.
			_ = connection.Conn().Close(unlockContext)
			invalidatedJobs, err = 0, errors.Join(err, fmt.Errorf("unlock the source: %w", unlockErr))
		}
	}()

	deleted, err := deleteJobs(ctx, connection, source)
	if err != nil {
		return 0, fmt.Errorf("invalidate the source's preview jobs: %w", err)
	}
	if err := whileExclusive(ctx); err != nil {
		return 0, err
	}

	return deleted, nil
}
