package jobs_test

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shutter/internal/database"
	"shutter/internal/database/dbtest"
	"shutter/internal/jobs"
	"shutter/internal/protocol"
)

var (
	start    = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	identity = jobs.Identity{SpaceID: "example-private", SourceID: "source-1", Kind: protocol.KindVideo}
	master   = jobs.Completion{
		MasterKey:  "masters/v1/example-private/source-1/video.webp",
		Width:      1920,
		Height:     1080,
		ObjectETag: "etag",
	}
)

func at(offset time.Duration) time.Time { return start.Add(offset) }

func submission(change func(*jobs.Submission)) jobs.Submission {
	expires := at(24 * time.Hour)
	input := jobs.Submission{Identity: identity, SourceCapability: "opaque-capability", CapabilityExpiresAt: &expires}
	if change != nil {
		change(&input)
	}

	return input
}

func source(id string) func(*jobs.Submission) {
	return func(input *jobs.Submission) { input.SourceID = id }
}

type harness struct {
	t      *testing.T
	ctx    context.Context
	pool   *pgxpool.Pool
	ledger *jobs.Postgres
}

func newHarness(t *testing.T) harness {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	pool := dbtest.New(t)

	return harness{t: t, ctx: ctx, pool: pool, ledger: jobs.NewPostgres(pool)}
}

func (h harness) submit(input jobs.Submission, now time.Time) jobs.SubmissionResult {
	h.t.Helper()

	result, err := h.ledger.Submit(h.ctx, input, now)
	if err != nil {
		h.t.Fatalf("submit: %v", err)
	}

	return result
}

func (h harness) claim(kind protocol.PreviewKind, now time.Time) *jobs.Claimed {
	h.t.Helper()

	claimed, err := h.ledger.Claim(h.ctx, kind, now)
	if err != nil {
		h.t.Fatalf("claim: %v", err)
	}

	return claimed
}

func (h harness) mustClaim(kind protocol.PreviewKind, now time.Time) jobs.Claimed {
	h.t.Helper()

	claimed := h.claim(kind, now)
	if claimed == nil {
		h.t.Fatal("expected a claim")
	}

	return *claimed
}

func (h harness) read(job jobs.Identity) *jobs.View {
	h.t.Helper()

	view, err := h.ledger.Read(h.ctx, job)
	if err != nil {
		h.t.Fatalf("read: %v", err)
	}

	return view
}

func (h harness) mustRead(job jobs.Identity) jobs.View {
	h.t.Helper()

	view := h.read(job)
	if view == nil {
		h.t.Fatal("expected the job to exist")
	}

	return *view
}

func (h harness) exec(sql string, arguments ...any) {
	h.t.Helper()

	if _, err := h.pool.Exec(h.ctx, sql, arguments...); err != nil {
		h.t.Fatalf("exec: %v", err)
	}
}

func TestSourceLockKeyMatchesJSONStringify(t *testing.T) {
	cases := []struct{ spaceID, sourceID, want string }{
		{"example-private", "source-1", `["example-private","source-1"]`},
		{"a", "b\x00c", `["a","b\u0000c"]`},
		{"a\x00b", "c", `["a\u0000b","c"]`},
		{`quo"te`, `back\slash`, `["quo\"te","back\\slash"]`},
		{"\b\f\n\r\t", "\x1f\x7f", `["\b\f\n\r\t","\u001f` + "\x7f" + `"]`},
		// JSON.stringify leaves these alone; Go's encoding/json would escape them.
		{"<&>", "é\u2028\u2029😀", `["<&>","é` + "\u2028\u2029" + `😀"]`},
	}
	for _, testCase := range cases {
		if got := jobs.SourceLockKey(testCase.spaceID, testCase.sourceID); got != testCase.want {
			t.Errorf("SourceLockKey(%q, %q) = %s, want %s", testCase.spaceID, testCase.sourceID, got, testCase.want)
		}
	}

	if strings.ContainsRune(jobs.SourceLockKey("a", "b\x00c"), 0) {
		t.Error("the lock key holds a NUL byte, which Postgres text cannot")
	}
	if jobs.SourceLockKey("a", "b\x00c") == jobs.SourceLockKey("a\x00b", "c") {
		t.Error("two identity pairs share one lock key")
	}
}

func TestConcurrentSubmissionsConvergeAndStaleTokensAreRejected(t *testing.T) {
	h := newHarness(t)

	dispositions := make([]string, 2)
	var group sync.WaitGroup
	for index, capability := range []string{"opaque-capability", "replacement"} {
		group.Add(1)
		go func() {
			defer group.Done()

			result, err := h.ledger.Submit(h.ctx, submission(func(input *jobs.Submission) {
				input.SourceCapability = capability
			}), start)
			if err != nil {
				t.Errorf("submit: %v", err)

				return
			}
			dispositions[index] = string(result.Disposition)
		}()
	}
	group.Wait()
	sort.Strings(dispositions)
	if !reflect.DeepEqual(dispositions, []string{"created", "existing"}) {
		t.Fatalf("dispositions = %v", dispositions)
	}

	claim := h.mustClaim(protocol.KindVideo, start)
	if claim.AttemptNumber != 1 || claim.ExecutionCycle != 0 || claim.Identity != identity {
		t.Fatalf("claim = %+v", claim)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(claim.ProcessingToken) {
		t.Fatalf("processing token %q is not a version 4 UUID", claim.ProcessingToken)
	}
	if view := h.mustRead(identity); view.Status != jobs.StatusProcessing || view.FailureCode != "" || view.Master != nil {
		t.Fatalf("processing view = %+v", view)
	}

	if accepted, err := h.ledger.Heartbeat(h.ctx, identity, claim.ProcessingToken, at(30*time.Second)); err != nil || !accepted {
		t.Fatalf("heartbeat = %v, %v", accepted, err)
	}
	var lease time.Time
	if err := h.pool.QueryRow(h.ctx, `select lease_expires_at from preview_jobs`).Scan(&lease); err != nil {
		t.Fatal(err)
	}
	if !lease.Equal(at(30*time.Second + jobs.ProcessingLease)) {
		t.Fatalf("lease after heartbeat = %v", lease)
	}

	if accepted, err := h.ledger.Complete(h.ctx, identity, "stale-token", master, start); err != nil || accepted {
		t.Fatalf("stale completion = %v, %v", accepted, err)
	}
	if accepted, err := h.ledger.Complete(h.ctx, identity, claim.ProcessingToken, master, start); err != nil || !accepted {
		t.Fatalf("completion = %v, %v", accepted, err)
	}
	if accepted, err := h.ledger.Heartbeat(h.ctx, identity, claim.ProcessingToken, at(time.Minute)); err != nil || accepted {
		t.Fatalf("heartbeat after completion = %v, %v", accepted, err)
	}

	view := h.mustRead(identity)
	want := jobs.View{
		Identity:       identity,
		Status:         jobs.StatusReady,
		ExecutionCycle: 0,
		AttemptNumber:  1,
		Master:         &jobs.MasterPreview{Width: 1920, Height: 1080},
	}
	if !reflect.DeepEqual(view, want) {
		t.Fatalf("ready view = %+v", view)
	}

	var stored struct {
		capability, token *string
		key, format, etag string
		leaseExpiresAt    *time.Time
	}
	if err := h.pool.QueryRow(h.ctx,
		`select source_capability, processing_token, master_key, master_format, object_etag, lease_expires_at from preview_jobs`,
	).Scan(&stored.capability, &stored.token, &stored.key, &stored.format, &stored.etag, &stored.leaseExpiresAt); err != nil {
		t.Fatal(err)
	}
	if stored.capability != nil || stored.token != nil || stored.leaseExpiresAt != nil ||
		stored.key != master.MasterKey || stored.format != "webp" || stored.etag != "etag" {
		t.Fatalf("stored completion = %+v", stored)
	}

	if result := h.submit(submission(nil), at(time.Hour)); result.Disposition != jobs.Existing || result.Job.Status != jobs.StatusReady {
		t.Fatalf("resubmitting a ready job = %+v", result)
	}
}

func TestOneJobIsClaimedOnceAcrossConcurrentConnections(t *testing.T) {
	h := newHarness(t)
	h.submit(submission(nil), start)

	claims := make([]*jobs.Claimed, 2)
	var group sync.WaitGroup
	for index := range claims {
		group.Add(1)
		go func() {
			defer group.Done()

			claimed, err := h.ledger.Claim(h.ctx, protocol.KindVideo, start)
			if err != nil {
				t.Errorf("claim: %v", err)
			}
			claims[index] = claimed
		}()
	}
	group.Wait()

	if (claims[0] == nil) == (claims[1] == nil) {
		t.Fatalf("claims = %+v, %+v; want exactly one", claims[0], claims[1])
	}
}

func TestClaimTakesTheOldestRunnableJobOfItsKind(t *testing.T) {
	h := newHarness(t)
	h.submit(submission(func(input *jobs.Submission) { input.SourceID, input.Kind = "a-pdf", protocol.KindPDF }), start)
	h.submit(submission(source("second")), start)
	h.submit(submission(source("first")), start)
	h.exec(`update preview_jobs set created_at = $1 where source_id = 'first'`, at(-time.Hour))

	if claimed := h.mustClaim(protocol.KindVideo, start); claimed.SourceID != "first" || claimed.SourceCapability != "opaque-capability" {
		t.Fatalf("first claim = %+v", claimed)
	}
	if claimed := h.mustClaim(protocol.KindVideo, start); claimed.SourceID != "second" {
		t.Fatalf("second claim = %+v", claimed)
	}
	if claimed := h.claim(protocol.KindVideo, start); claimed != nil {
		t.Fatalf("third claim = %+v, want none", claimed)
	}
	if claimed := h.mustClaim(protocol.KindPDF, start); claimed.SourceID != "a-pdf" {
		t.Fatalf("pdf claim = %+v", claimed)
	}
}

func TestRetrySchedulingTerminalFailureAndReactivation(t *testing.T) {
	h := newHarness(t)
	h.submit(submission(nil), start)

	now := start
	for attempt := int64(1); attempt <= jobs.MaxAttempts; attempt++ {
		claim := h.mustClaim(protocol.KindVideo, now)
		if claim.AttemptNumber != attempt {
			t.Fatalf("attempt %d claimed as %d", attempt, claim.AttemptNumber)
		}

		failure, err := h.ledger.Fail(h.ctx, identity, claim.ProcessingToken, jobs.Failure{Retryable: true}, now)
		if err != nil {
			t.Fatalf("fail: %v", err)
		}
		if attempt == jobs.MaxAttempts {
			if failure.Outcome != jobs.FailureTerminal {
				t.Fatalf("last attempt's outcome = %v", failure.Outcome)
			}

			break
		}

		delay := jobs.RetryDelays[attempt-1]
		if failure.Outcome != jobs.FailureRetryScheduled || !failure.NextAttemptAt.Equal(now.Add(delay)) {
			t.Fatalf("attempt %d failure = %+v", attempt, failure)
		}
		if view := h.mustRead(identity); view.Status != jobs.StatusPending {
			t.Fatalf("after a scheduled retry the job is %s", view.Status)
		}
		if early := h.claim(protocol.KindVideo, now.Add(delay-time.Millisecond)); early != nil {
			t.Fatalf("attempt %d was claimable before its retry time", attempt+1)
		}
		now = now.Add(delay)
	}

	view := h.mustRead(identity)
	if view.Status != jobs.StatusFailed || view.FailureCode != protocol.FailureAttemptsExhausted || view.AttemptNumber != jobs.MaxAttempts {
		t.Fatalf("exhausted view = %+v", view)
	}

	reactivated := h.submit(submission(nil), now.Add(time.Second))
	if reactivated.Disposition != jobs.Reactivated || reactivated.Job.Status != jobs.StatusPending ||
		reactivated.Job.ExecutionCycle != 1 || reactivated.Job.AttemptNumber != 0 || reactivated.Job.FailureCode != "" {
		t.Fatalf("reactivation = %+v", reactivated)
	}
	if claim := h.mustClaim(protocol.KindVideo, now.Add(time.Second)); claim.ExecutionCycle != 1 || claim.AttemptNumber != 1 {
		t.Fatalf("claim after reactivation = %+v", claim)
	}
}

func TestTerminalFailuresKeepTheirCodeAndAreNotReactivated(t *testing.T) {
	h := newHarness(t)

	cases := []struct {
		sourceID string
		failure  jobs.Failure
		want     protocol.FailureCode
	}{
		{"named", jobs.Failure{Code: protocol.FailureUnsupportedMedia}, protocol.FailureUnsupportedMedia},
		{"unnamed", jobs.Failure{}, protocol.FailureInternalInvariant},
		// A retryable failure's own code is not kept: retries are either scheduled or exhausted.
		{"retryable", jobs.Failure{Retryable: true, Code: protocol.FailureSourceMissing}, ""},
	}
	for _, testCase := range cases {
		job := jobs.Identity{SpaceID: identity.SpaceID, SourceID: testCase.sourceID, Kind: protocol.KindVideo}
		h.submit(submission(source(testCase.sourceID)), start)
		claim := h.mustClaim(protocol.KindVideo, start)

		if stale, err := h.ledger.Fail(h.ctx, job, "stale-token", testCase.failure, start); err != nil || stale.Outcome != jobs.FailureStale {
			t.Fatalf("%s: stale failure = %+v, %v", testCase.sourceID, stale, err)
		}
		result, err := h.ledger.Fail(h.ctx, job, claim.ProcessingToken, testCase.failure, start)
		if err != nil {
			t.Fatalf("%s: fail: %v", testCase.sourceID, err)
		}

		view := h.mustRead(job)
		if testCase.want == "" {
			if result.Outcome != jobs.FailureRetryScheduled || view.Status != jobs.StatusPending || view.FailureCode != "" {
				t.Fatalf("%s: result %+v, view %+v", testCase.sourceID, result, view)
			}

			continue
		}
		if result.Outcome != jobs.FailureTerminal || view.Status != jobs.StatusFailed || view.FailureCode != testCase.want {
			t.Fatalf("%s: result %+v, view %+v", testCase.sourceID, result, view)
		}
		if again := h.submit(submission(source(testCase.sourceID)), at(time.Hour)); again.Disposition != jobs.Existing || again.Job.FailureCode != testCase.want {
			t.Fatalf("%s: resubmission = %+v", testCase.sourceID, again)
		}
	}
}

func TestRetryableFailureNearTheDeadlineIsTerminal(t *testing.T) {
	h := newHarness(t)
	h.submit(submission(func(input *jobs.Submission) {
		expires := at(90 * time.Second)
		input.CapabilityExpiresAt = &expires
	}), start)

	// The first retry would land at +60s, inside the deadline.
	first := h.mustClaim(protocol.KindVideo, start)
	if result, err := h.ledger.Fail(h.ctx, identity, first.ProcessingToken, jobs.Failure{Retryable: true}, start); err != nil || result.Outcome != jobs.FailureRetryScheduled {
		t.Fatalf("first failure = %+v, %v", result, err)
	}

	// The second would land at +360s, past it.
	second := h.mustClaim(protocol.KindVideo, at(time.Minute))
	if result, err := h.ledger.Fail(h.ctx, identity, second.ProcessingToken, jobs.Failure{Retryable: true}, at(time.Minute)); err != nil || result.Outcome != jobs.FailureTerminal {
		t.Fatalf("second failure = %+v, %v", result, err)
	}
	if view := h.mustRead(identity); view.FailureCode != protocol.FailureAttemptsExhausted {
		t.Fatalf("view = %+v", view)
	}
}

func TestReleaseHandsAClaimBackWithoutSpendingTheAttempt(t *testing.T) {
	h := newHarness(t)
	h.submit(submission(nil), start)
	claim := h.mustClaim(protocol.KindVideo, start)
	if claim.AttemptNumber != 1 {
		t.Fatalf("claim = %+v", claim)
	}

	if _, released, err := h.ledger.Release(h.ctx, identity, "stale-token", start); err != nil || released {
		t.Fatalf("stale release = %v, %v", released, err)
	}

	releasedAt := at(time.Second)
	claimableAt := releasedAt.Add(jobs.ClaimReleaseDelay)
	next, released, err := h.ledger.Release(h.ctx, identity, claim.ProcessingToken, releasedAt)
	if err != nil || !released || !next.Equal(claimableAt) {
		t.Fatalf("release = %v, %v, %v", next, released, err)
	}
	if _, released, err := h.ledger.Release(h.ctx, identity, claim.ProcessingToken, releasedAt); err != nil || released {
		t.Fatalf("second release = %v, %v", released, err)
	}
	if view := h.mustRead(identity); view.Status != jobs.StatusPending || view.AttemptNumber != 0 {
		t.Fatalf("released view = %+v", view)
	}

	if early := h.claim(protocol.KindVideo, releasedAt); early != nil {
		t.Fatalf("claim before the release delay = %+v", early)
	}
	if again := h.mustClaim(protocol.KindVideo, claimableAt); again.AttemptNumber != 1 {
		t.Fatalf("claim after the release delay = %+v", again)
	}
}

func TestNextAttemptAtFindsEachKindsNextRetry(t *testing.T) {
	h := newHarness(t)
	h.submit(submission(nil), start)
	h.submit(submission(source("source-2")), start)
	h.submit(submission(func(input *jobs.Submission) { input.SourceID, input.Kind = "source-3", protocol.KindPDF }), start)

	for _, kind := range []protocol.PreviewKind{protocol.KindVideo, protocol.KindVideo, protocol.KindPDF} {
		claim := h.mustClaim(kind, start)
		failedAt := start
		if claim.SourceID == "source-2" {
			failedAt = at(5 * time.Second)
		}

		result, err := h.ledger.Fail(h.ctx, claim.Identity, claim.ProcessingToken, jobs.Failure{Retryable: true}, failedAt)
		if err != nil || result.Outcome != jobs.FailureRetryScheduled || !result.NextAttemptAt.Equal(failedAt.Add(jobs.RetryDelays[0])) {
			t.Fatalf("failure of %s = %+v, %v", claim.SourceID, result, err)
		}
	}

	next := func(kind protocol.PreviewKind, after time.Time) *time.Time {
		t.Helper()

		found, err := h.ledger.NextAttemptAt(h.ctx, kind, after)
		if err != nil {
			t.Fatalf("next attempt: %v", err)
		}

		return found
	}

	if found := next(protocol.KindVideo, start); found == nil || !found.Equal(at(60*time.Second)) || found.Location() != time.UTC {
		t.Fatalf("video after start = %v", found)
	}
	if found := next(protocol.KindVideo, at(60*time.Second)); found == nil || !found.Equal(at(65*time.Second)) {
		t.Fatalf("video after +60s = %v", found)
	}
	if found := next(protocol.KindVideo, at(65*time.Second)); found != nil {
		t.Fatalf("video after +65s = %v, want none", found)
	}
	if found := next(protocol.KindPDF, start); found == nil || !found.Equal(at(60*time.Second)) {
		t.Fatalf("pdf after start = %v", found)
	}
}

func TestMaintainExpiresPendingJobsAndRecoversLeases(t *testing.T) {
	h := newHarness(t)
	h.submit(submission(func(input *jobs.Submission) {
		expires := at(time.Minute)
		input.CapabilityExpiresAt = &expires
	}), start)

	swept, err := h.ledger.Maintain(h.ctx, at(61*time.Second), 100)
	if err != nil {
		t.Fatalf("maintain: %v", err)
	}
	if want := (jobs.Maintenance{ExpiredPendingJobs: 1, RunnableKinds: []protocol.PreviewKind{}}); !reflect.DeepEqual(swept, want) {
		t.Fatalf("expiry sweep = %+v", swept)
	}
	if view := h.mustRead(identity); view.Status != jobs.StatusFailed || view.FailureCode != protocol.FailureSourceExpired {
		t.Fatalf("expired view = %+v", view)
	}

	h.exec(`truncate table preview_jobs`)
	h.submit(submission(nil), start)
	h.mustClaim(protocol.KindVideo, start)

	if early, err := h.ledger.Maintain(h.ctx, at(jobs.ProcessingLease-time.Millisecond), 100); err != nil || early.RecoveredLeases != 0 || len(early.RunnableKinds) != 0 {
		t.Fatalf("sweep inside the lease = %+v, %v", early, err)
	}

	recoveredAt := at(jobs.ProcessingLease + time.Millisecond)
	swept, err = h.ledger.Maintain(h.ctx, recoveredAt, 100)
	if err != nil {
		t.Fatalf("maintain: %v", err)
	}
	if want := (jobs.Maintenance{RecoveredLeases: 1, RunnableKinds: []protocol.PreviewKind{protocol.KindVideo}}); !reflect.DeepEqual(swept, want) {
		t.Fatalf("recovery sweep = %+v", swept)
	}
	if again := h.mustClaim(protocol.KindVideo, recoveredAt); again.AttemptNumber != 2 {
		t.Fatalf("claim after recovery = %+v", again)
	}
}

func TestMaintainFailsALostLeaseOnceAttemptsAreSpent(t *testing.T) {
	h := newHarness(t)
	h.submit(submission(nil), start)
	h.mustClaim(protocol.KindVideo, start)
	h.exec(`update preview_jobs set attempt_number = $1`, jobs.MaxAttempts)

	swept, err := h.ledger.Maintain(h.ctx, at(jobs.ProcessingLease), 100)
	if err != nil || swept.RecoveredLeases != 1 || len(swept.RunnableKinds) != 0 {
		t.Fatalf("sweep = %+v, %v", swept, err)
	}
	if view := h.mustRead(identity); view.Status != jobs.StatusFailed || view.FailureCode != protocol.FailureAttemptsExhausted {
		t.Fatalf("view = %+v", view)
	}

	var capability *string
	if err := h.pool.QueryRow(h.ctx, `select source_capability from preview_jobs`).Scan(&capability); err != nil || capability != nil {
		t.Fatalf("stored capability = %v, %v", capability, err)
	}
}

func TestMaintainListsRunnableKindsMostUrgentFirstUpToTheLimit(t *testing.T) {
	h := newHarness(t)
	submitWithDeadline := func(sourceID string, kind protocol.PreviewKind, expires time.Duration) {
		h.submit(submission(func(input *jobs.Submission) {
			deadline := at(expires)
			input.SourceID, input.Kind, input.CapabilityExpiresAt = sourceID, kind, &deadline
		}), start)
	}
	submitWithDeadline("relaxed", protocol.KindVideo, 3*time.Hour)
	submitWithDeadline("urgent", protocol.KindPDF, time.Hour)
	submitWithDeadline("middling", protocol.KindVideo, 2*time.Hour)
	// A job waiting for its retry time is not runnable yet.
	submitWithDeadline("waiting", protocol.KindPDF, 30*time.Minute)
	h.exec(`update preview_jobs set next_attempt_at = $1 where source_id = 'waiting'`, at(10*time.Minute))

	swept, err := h.ledger.Maintain(h.ctx, at(time.Minute), 2)
	if err != nil {
		t.Fatalf("maintain: %v", err)
	}
	if want := []protocol.PreviewKind{protocol.KindPDF, protocol.KindVideo}; !reflect.DeepEqual(swept.RunnableKinds, want) {
		t.Fatalf("runnable kinds = %v", swept.RunnableKinds)
	}
}

func TestResolverSourceGetsTheFullRetryWindowAndExhaustsIt(t *testing.T) {
	h := newHarness(t)
	resolverJob := jobs.Submission{Identity: identity}
	h.submit(resolverJob, start)

	var (
		deadline   time.Time
		capability *string
	)
	if err := h.pool.QueryRow(h.ctx, `select retry_deadline_at, source_capability from preview_jobs`).Scan(&deadline, &capability); err != nil {
		t.Fatal(err)
	}
	if capability != nil || !deadline.Equal(at(jobs.RetryWindow)) {
		t.Fatalf("stored capability %v, deadline %v", capability, deadline)
	}
	if claimed := h.mustClaim(protocol.KindVideo, start); claimed.SourceID != "source-1" || claimed.AttemptNumber != 1 || claimed.SourceCapability != "" {
		t.Fatalf("claim = %+v", claimed)
	}

	h.exec(`truncate table preview_jobs`)
	h.submit(resolverJob, start)
	if _, err := h.ledger.Maintain(h.ctx, at(jobs.RetryWindow+time.Millisecond), 100); err != nil {
		t.Fatalf("maintain: %v", err)
	}
	if view := h.mustRead(identity); view.Status != jobs.StatusFailed || view.FailureCode != protocol.FailureAttemptsExhausted {
		t.Fatalf("view = %+v", view)
	}

	// The claim sweeps expired jobs too, so one past its window is never handed out.
	h.exec(`truncate table preview_jobs`)
	h.submit(resolverJob, start)
	if claimed := h.claim(protocol.KindVideo, at(jobs.RetryWindow)); claimed != nil {
		t.Fatalf("claim at the deadline = %+v", claimed)
	}
	if view := h.mustRead(identity); view.FailureCode != protocol.FailureAttemptsExhausted {
		t.Fatalf("view after the claim's sweep = %+v", view)
	}
}

func TestRetryDeadlineIsBoundedByTheRetryWindow(t *testing.T) {
	h := newHarness(t)
	h.submit(submission(func(input *jobs.Submission) {
		expires := at(48 * time.Hour)
		input.CapabilityExpiresAt = &expires
	}), start)

	var deadline time.Time
	if err := h.pool.QueryRow(h.ctx, `select retry_deadline_at from preview_jobs`).Scan(&deadline); err != nil {
		t.Fatal(err)
	}
	if !deadline.Equal(at(jobs.RetryWindow)) {
		t.Fatalf("deadline = %v", deadline)
	}
}

func TestReadyJobWithIncompleteOutputIsRepresentedAsFailed(t *testing.T) {
	h := newHarness(t)
	h.submit(submission(nil), start)
	claim := h.mustClaim(protocol.KindVideo, start)
	if accepted, err := h.ledger.Complete(h.ctx, identity, claim.ProcessingToken, master, start); err != nil || !accepted {
		t.Fatalf("completion = %v, %v", accepted, err)
	}
	h.exec(`update preview_jobs set master_height = null`)

	view := h.mustRead(identity)
	if view.Status != jobs.StatusReady || view.Master != nil || view.FailureCode != protocol.FailureInternalInvariant {
		t.Fatalf("view = %+v", view)
	}

	if missing := h.read(jobs.Identity{SpaceID: "example-private", SourceID: "absent", Kind: protocol.KindVideo}); missing != nil {
		t.Fatalf("read of a job that does not exist = %+v", missing)
	}
}

func TestSourcePurgeCommitsInvalidationBeforeCleanupAndNeverResurrectsJobs(t *testing.T) {
	h := newHarness(t)
	sourceIdentity := jobs.SourceIdentity{SpaceID: identity.SpaceID, SourceID: identity.SourceID}
	h.submit(submission(nil), start)
	h.submit(submission(func(input *jobs.Submission) { input.Kind = protocol.KindPDF }), start)
	h.submit(submission(source("unrelated-source")), start)
	claim := h.mustClaim(protocol.KindVideo, start)

	unavailable := errors.New("edge purge unavailable")
	invalidated, err := h.ledger.WithInvalidatedSource(h.ctx, sourceIdentity, func(ctx context.Context) error {
		if view := h.read(identity); view != nil {
			t.Errorf("the job was still readable during cleanup: %+v", view)
		}

		return unavailable
	})
	if !errors.Is(err, unavailable) || invalidated != 0 {
		t.Fatalf("failed purge = %d, %v", invalidated, err)
	}

	if view := h.read(identity); view != nil {
		t.Fatalf("the failed cleanup resurrected the job: %+v", view)
	}
	if accepted, err := h.ledger.Complete(h.ctx, identity, claim.ProcessingToken, master, start); err != nil || accepted {
		t.Fatalf("completion after the purge = %v, %v", accepted, err)
	}

	ran := false
	invalidated, err = h.ledger.WithInvalidatedSource(h.ctx, sourceIdentity, func(context.Context) error {
		ran = true

		return nil
	})
	if err != nil || invalidated != 0 || !ran {
		t.Fatalf("retried purge = %d, %v, ran %v", invalidated, err, ran)
	}

	unrelated := jobs.SourceIdentity{SpaceID: identity.SpaceID, SourceID: "unrelated-source"}
	if invalidated, err := h.ledger.WithInvalidatedSource(h.ctx, unrelated, func(context.Context) error { return nil }); err != nil || invalidated != 1 {
		t.Fatalf("purge of the other source = %d, %v", invalidated, err)
	}
}

func (h harness) waitingAdvisoryLocks() int {
	h.t.Helper()

	var waiting int
	if err := h.pool.QueryRow(h.ctx,
		`select count(*) from pg_locks where locktype = 'advisory' and not granted
		   and database = (select oid from pg_database where datname = current_database())`,
	).Scan(&waiting); err != nil {
		h.t.Fatal(err)
	}

	return waiting
}

func (h harness) heldAdvisoryLocks() int {
	h.t.Helper()

	var held int
	if err := h.pool.QueryRow(h.ctx,
		`select count(*) from pg_locks where locktype = 'advisory' and granted
		   and database = (select oid from pg_database where datname = current_database())`,
	).Scan(&held); err != nil {
		h.t.Fatal(err)
	}

	return held
}

func TestSourcePurgeExcludesItsSourceAcrossCleanupWithoutBlockingOthers(t *testing.T) {
	h := newHarness(t)
	sourceIdentity := jobs.SourceIdentity{SpaceID: identity.SpaceID, SourceID: identity.SourceID}
	h.submit(submission(nil), start)
	claim := h.mustClaim(protocol.KindVideo, start)

	cleanupStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	purged := make(chan error, 1)
	go func() {
		_, err := h.ledger.WithInvalidatedSource(h.ctx, sourceIdentity, func(context.Context) error {
			close(cleanupStarted)
			<-releaseCleanup

			return nil
		})
		purged <- err
	}()
	<-cleanupStarted

	type completion struct {
		accepted bool
		err      error
	}
	completed := make(chan completion, 1)
	go func() {
		accepted, err := h.ledger.Complete(h.ctx, identity, claim.ProcessingToken, master, start)
		completed <- completion{accepted, err}
	}()

	type submitted struct {
		result jobs.SubmissionResult
		err    error
	}
	resubmitted := make(chan submitted, 1)
	go func() {
		result, err := h.ledger.Submit(h.ctx, submission(nil), start)
		resubmitted <- submitted{result, err}
	}()

	// Both are parked on the source's lock, not merely slow to start.
	for deadline := time.Now().Add(10 * time.Second); h.waitingAdvisoryLocks() != 2; {
		if time.Now().After(deadline) {
			t.Fatalf("%d statements wait on the source lock, want 2", h.waitingAdvisoryLocks())
		}
		time.Sleep(10 * time.Millisecond)
	}

	if unrelated := h.submit(submission(source("unrelated-source")), start); unrelated.Disposition != jobs.Created {
		t.Fatalf("unrelated submission = %+v", unrelated)
	}
	select {
	case result := <-completed:
		t.Fatalf("the completion settled during cleanup: %+v", result)
	case result := <-resubmitted:
		t.Fatalf("the submission settled during cleanup: %+v", result)
	default:
	}

	close(releaseCleanup)
	if err := <-purged; err != nil {
		t.Fatalf("purge: %v", err)
	}
	if result := <-completed; result.err != nil || result.accepted {
		t.Fatalf("completion after the purge = %+v", result)
	}
	if result := <-resubmitted; result.err != nil || result.result.Disposition != jobs.Created {
		t.Fatalf("submission after the purge = %+v", result)
	}
	if held := h.heldAdvisoryLocks(); held != 0 {
		t.Fatalf("%d advisory locks are still held", held)
	}
}

func TestCancelledCleanupStillReleasesTheSourceAndLeavesNoTransactionOpen(t *testing.T) {
	h := newHarness(t)
	sourceIdentity := jobs.SourceIdentity{SpaceID: identity.SpaceID, SourceID: identity.SourceID}
	h.submit(submission(nil), start)

	cancellable, cancel := context.WithCancel(h.ctx)
	_, err := h.ledger.WithInvalidatedSource(cancellable, sourceIdentity, func(ctx context.Context) error {
		cancel()

		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled purge returned %v", err)
	}

	if held := h.heldAdvisoryLocks(); held != 0 {
		t.Fatalf("%d advisory locks survived the cancelled purge", held)
	}
	if view := h.read(identity); view != nil {
		t.Fatalf("the job survived the purge: %+v", view)
	}

	// A request whose context is already over fails without leaving work behind.
	if _, err := h.ledger.Submit(cancellable, submission(nil), start); err == nil {
		t.Fatal("a submission on a cancelled context succeeded")
	}
	if _, err := h.ledger.Claim(cancellable, protocol.KindVideo, start); err == nil {
		t.Fatal("a claim on a cancelled context succeeded")
	}

	var open int
	if err := h.pool.QueryRow(h.ctx,
		`select count(*) from pg_stat_activity where datname = current_database() and state like 'idle in transaction%'`,
	).Scan(&open); err != nil {
		t.Fatal(err)
	}
	if open != 0 {
		t.Fatalf("%d sessions sit idle in a transaction", open)
	}
	if result := h.submit(submission(nil), start); result.Disposition != jobs.Created {
		t.Fatalf("submission after the cancelled purge = %+v", result)
	}
}

// statementLog records every statement a pool sends, transaction control included.
type statementLog struct {
	mutex      sync.Mutex
	statements []string
}

func (log *statementLog) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	log.mutex.Lock()
	defer log.mutex.Unlock()
	log.statements = append(log.statements, data.SQL)

	return ctx
}

func (log *statementLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (log *statementLog) take() int {
	log.mutex.Lock()
	defer log.mutex.Unlock()

	count := len(log.statements)
	log.statements = nil

	return count
}

// The Node Control pins how many statements each route sends Postgres
// (round-trips.test.ts). These are the ledger's share of those counts.
func TestEachOperationSendsTheStatementsTheNodeLedgerSends(t *testing.T) {
	target := dbtest.NewURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if _, err := database.MigrateURL(ctx, target); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	config, err := pgxpool.ParseConfig(target)
	if err != nil {
		t.Fatal(err)
	}
	log := &statementLog{}
	config.ConnConfig.Tracer = log
	config.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	ledger := jobs.NewPostgres(pool, jobs.WithProcessingTokens(func() string { return "fixed-token" }))
	sourceIdentity := jobs.SourceIdentity{SpaceID: identity.SpaceID, SourceID: identity.SourceID}
	steps := []struct {
		name string
		want int
		run  func() error
	}{
		// begin, source lock, insert, commit.
		{"submit", 4, func() error { _, err := ledger.Submit(ctx, submission(nil), start); return err }},
		// begin, source lock, insert, select for update, commit.
		{"submit, existing", 5, func() error { _, err := ledger.Submit(ctx, submission(nil), start); return err }},
		{"read", 1, func() error { _, err := ledger.Read(ctx, identity); return err }},
		// begin, expiry sweep, claim, commit.
		{"claim", 4, func() error { _, err := ledger.Claim(ctx, protocol.KindVideo, start); return err }},
		{"heartbeat", 1, func() error { _, err := ledger.Heartbeat(ctx, identity, "fixed-token", start); return err }},
		// begin, select for update, update, commit.
		{"fail", 4, func() error {
			_, err := ledger.Fail(ctx, identity, "fixed-token", jobs.Failure{Retryable: true}, start)

			return err
		}},
		{"next attempt", 1, func() error { _, err := ledger.NextAttemptAt(ctx, protocol.KindVideo, start); return err }},
		{"claim again", 4, func() error { _, err := ledger.Claim(ctx, protocol.KindVideo, at(time.Minute)); return err }},
		{"release", 1, func() error { _, _, err := ledger.Release(ctx, identity, "fixed-token", at(time.Minute)); return err }},
		{"claim a third time", 4, func() error { _, err := ledger.Claim(ctx, protocol.KindVideo, at(2*time.Minute)); return err }},
		// begin, source lock, update, commit.
		{"complete", 4, func() error {
			_, err := ledger.Complete(ctx, identity, "fixed-token", master, at(2*time.Minute))

			return err
		}},
		// begin, expiry sweep, lease recovery, runnable kinds, commit.
		{"maintain", 5, func() error { _, err := ledger.Maintain(ctx, at(2*time.Minute), 100); return err }},
		// session lock, begin, delete, commit, unlock.
		{"purge", 5, func() error {
			_, err := ledger.WithInvalidatedSource(ctx, sourceIdentity, func(context.Context) error { return nil })

			return err
		}},
	}
	for _, step := range steps {
		log.take()
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := log.take(); got != step.want {
			t.Errorf("%s sent %d statements, want %d", step.name, got, step.want)
		}
	}
}
