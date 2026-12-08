package recovery

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"shutter/internal/jobs"
	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

var start = time.Date(2026, 7, 12, 0, 0, 0, 0, time.UTC)

type logEntry struct {
	level telemetry.Level
	event protocol.Event
}

type recordingLogger struct {
	mu      sync.Mutex
	entries []logEntry
}

func (logger *recordingLogger) Emit(level telemetry.Level, event protocol.Event) {
	logger.mu.Lock()
	defer logger.mu.Unlock()

	logger.entries = append(logger.entries, logEntry{level: level, event: event})
}

func (logger *recordingLogger) Shutdown(context.Context) error { return nil }

func (logger *recordingLogger) recorded() []logEntry {
	logger.mu.Lock()
	defer logger.mu.Unlock()

	return append([]logEntry(nil), logger.entries...)
}

type scheduled struct {
	kind protocol.PreviewKind
	at   time.Time
}

type recordingRequests struct {
	dispatched []protocol.PreviewKind
	scheduled  []scheduled
}

func (requests *recordingRequests) Dispatch(kind protocol.PreviewKind) {
	requests.dispatched = append(requests.dispatched, kind)
}

func (requests *recordingRequests) ScheduleDispatch(kind protocol.PreviewKind, at time.Time) {
	requests.scheduled = append(requests.scheduled, scheduled{kind: kind, at: at})
}

// ledger is a job ledger that answers a sweep from fixed values.
type ledger struct {
	maintenance  jobs.Maintenance
	nextAttempts map[protocol.PreviewKind]time.Time
	maintainedAt time.Time
	limit        int
	readAfter    map[protocol.PreviewKind]time.Time
}

func (fake *ledger) Maintain(_ context.Context, now time.Time, limit int) (jobs.Maintenance, error) {
	fake.maintainedAt, fake.limit = now, limit

	return fake.maintenance, nil
}

func (fake *ledger) NextAttemptAt(_ context.Context, kind protocol.PreviewKind, after time.Time) (*time.Time, error) {
	if fake.readAfter == nil {
		fake.readAfter = map[protocol.PreviewKind]time.Time{}
	}
	fake.readAfter[kind] = after

	next, pending := fake.nextAttempts[kind]
	if !pending || !next.After(after) {
		return nil, nil
	}

	return &next, nil
}

func sweepRuntime(lifecycle Lifecycle, logger telemetry.Logger, now time.Time) Runtime {
	return Runtime{
		Logger:    logger,
		Lifecycle: lifecycle,
		Now:       func() time.Time { return now },
		Drain:     func(protocol.PreviewKind) <-chan struct{} { return closedChannel() },
	}
}

func closedChannel() <-chan struct{} {
	done := make(chan struct{})
	close(done)

	return done
}

func TestSweepRequestsOneDrainPerKindWithRunnableWorkHoweverManyJobsItHas(t *testing.T) {
	logger := &recordingLogger{}
	lifecycle := &ledger{maintenance: jobs.Maintenance{
		RunnableKinds: []protocol.PreviewKind{protocol.KindPDF, protocol.KindVideo, protocol.KindVideo},
	}}
	requests := &recordingRequests{}

	result, err := RunSweep(context.Background(), sweepRuntime(lifecycle, logger, start), requests)
	if err != nil {
		t.Fatal(err)
	}

	want := Result{RunnableJobs: 3, DrainedKinds: []protocol.PreviewKind{protocol.KindVideo, protocol.KindPDF}}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("result = %+v, want %+v", result, want)
	}
	if !reflect.DeepEqual(requests.dispatched, []protocol.PreviewKind{protocol.KindVideo, protocol.KindPDF}) {
		t.Fatalf("dispatched %v", requests.dispatched)
	}
	if len(requests.scheduled) != 0 {
		t.Fatalf("scheduled %v", requests.scheduled)
	}
	if !lifecycle.maintainedAt.Equal(start) || lifecycle.limit != BatchSize {
		t.Fatalf("maintained at %v with limit %d", lifecycle.maintainedAt, lifecycle.limit)
	}

	count := int64(3)
	wantLog := []logEntry{{telemetry.Info, protocol.Event{Event: "control.recovery.completed", Count: &count}}}
	if got := logger.recorded(); !reflect.DeepEqual(got, wantLog) {
		t.Fatalf("logged %+v, want %+v", got, wantLog)
	}
}

func TestSweepCountsARecoveredLeaseAndDrainsItsKind(t *testing.T) {
	logger := &recordingLogger{}
	lifecycle := &ledger{maintenance: jobs.Maintenance{
		ExpiredPendingJobs: 2,
		RecoveredLeases:    1,
		RunnableKinds:      []protocol.PreviewKind{protocol.KindVideo},
	}}
	requests := &recordingRequests{}

	result, err := RunSweep(context.Background(), sweepRuntime(lifecycle, logger, start.Add(16*time.Minute)), requests)
	if err != nil {
		t.Fatal(err)
	}

	want := Result{
		ExpiredPendingJobs: 2, RecoveredLeases: 1, RunnableJobs: 1,
		DrainedKinds: []protocol.PreviewKind{protocol.KindVideo},
	}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("result = %+v, want %+v", result, want)
	}
	if !reflect.DeepEqual(requests.dispatched, []protocol.PreviewKind{protocol.KindVideo}) {
		t.Fatalf("dispatched %v", requests.dispatched)
	}
	if entries := logger.recorded(); len(entries) != 1 || *entries[0].event.Count != 4 {
		t.Fatalf("logged %+v", entries)
	}
}

func TestSweepSchedulesEachKindsNextRetryInsteadOfDrainingEarly(t *testing.T) {
	logger := &recordingLogger{}
	retryAt := start.Add(time.Minute)
	lifecycle := &ledger{nextAttempts: map[protocol.PreviewKind]time.Time{protocol.KindVideo: retryAt}}
	requests := &recordingRequests{}
	now := start.Add(time.Second)

	result, err := RunSweep(context.Background(), sweepRuntime(lifecycle, logger, now), requests)
	if err != nil {
		t.Fatal(err)
	}

	if len(requests.dispatched) != 0 || len(result.DrainedKinds) != 0 {
		t.Fatalf("dispatched %v", requests.dispatched)
	}
	if want := []scheduled{{protocol.KindVideo, retryAt}}; !reflect.DeepEqual(requests.scheduled, want) {
		t.Fatalf("scheduled %v, want %v", requests.scheduled, want)
	}
	for _, kind := range previewKinds {
		if !lifecycle.readAfter[kind].Equal(now) {
			t.Fatalf("read the next %s retry after %v", kind, lifecycle.readAfter[kind])
		}
	}
	// A sweep that found nothing to do logs nothing.
	if entries := logger.recorded(); len(entries) != 0 {
		t.Fatalf("logged %+v", entries)
	}
}

func TestSweepReportsALedgerFailure(t *testing.T) {
	failure := errors.New("database unavailable")
	requests := &recordingRequests{}

	_, err := RunSweep(context.Background(), sweepRuntime(&failingReads{err: failure}, &recordingLogger{}, start), requests)
	if !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
}

type failingReads struct{ err error }

func (fake *failingReads) Maintain(context.Context, time.Time, int) (jobs.Maintenance, error) {
	return jobs.Maintenance{}, nil
}

func (fake *failingReads) NextAttemptAt(context.Context, protocol.PreviewKind, time.Time) (*time.Time, error) {
	return nil, fake.err
}

type pendingJob struct {
	kind          protocol.PreviewKind
	nextAttemptAt time.Time
	// failAgainAfter, when positive, makes the job fail again when drained and
	// reschedules it that far out.
	failAgainAfter time.Duration
}

type drainedAt struct {
	kind protocol.PreviewKind
	at   time.Duration
}

// fakeJobs is pending jobs as the sweep and the retry timer see them: each
// kind's `next_attempt_at` values. A drain claims every due job of its kind.
type fakeJobs struct {
	mu            sync.Mutex
	origin        time.Time
	pending       []*pendingJob
	drained       []drainedAt
	maintains     int
	maintainError error
	nextError     error
	// neverEnds makes every drain stay in flight.
	neverEnds bool
}

func (fake *fakeJobs) Maintain(_ context.Context, now time.Time, _ int) (jobs.Maintenance, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	fake.maintains++
	if err := fake.maintainError; err != nil {
		fake.maintainError = nil

		return jobs.Maintenance{}, err
	}

	maintenance := jobs.Maintenance{}
	for _, job := range fake.pending {
		if !job.nextAttemptAt.After(now) {
			maintenance.RunnableKinds = append(maintenance.RunnableKinds, job.kind)
		}
	}

	return maintenance, nil
}

func (fake *fakeJobs) NextAttemptAt(_ context.Context, kind protocol.PreviewKind, after time.Time) (*time.Time, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.nextError != nil {
		return nil, fake.nextError
	}

	var earliest *time.Time
	for _, job := range fake.pending {
		if job.kind == kind && job.nextAttemptAt.After(after) && (earliest == nil || job.nextAttemptAt.Before(*earliest)) {
			next := job.nextAttemptAt
			earliest = &next
		}
	}

	return earliest, nil
}

func (fake *fakeJobs) drain(kind protocol.PreviewKind) <-chan struct{} {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	now := time.Now()
	fake.drained = append(fake.drained, drainedAt{kind: kind, at: now.Sub(fake.origin)})
	if fake.neverEnds {
		return make(chan struct{})
	}

	kept := fake.pending[:0]
	for _, job := range fake.pending {
		due := job.kind == kind && !job.nextAttemptAt.After(now)
		if due && job.failAgainAfter > 0 {
			job.nextAttemptAt = now.Add(job.failAgainAfter)
		}
		if !due || job.failAgainAfter > 0 {
			kept = append(kept, job)
		}
	}
	fake.pending = kept

	return closedChannel()
}

func (fake *fakeJobs) drains() []drainedAt {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return append([]drainedAt(nil), fake.drained...)
}

func (fake *fakeJobs) maintained() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return fake.maintains
}

// newTimedDispatch builds a JobDispatch on the bubble's clock.
func newTimedDispatch(logger telemetry.Logger) (*fakeJobs, *JobDispatch) {
	fake := &fakeJobs{origin: time.Now()}

	return fake, NewJobDispatch(Runtime{Logger: logger, Lifecycle: fake, Now: time.Now, Drain: fake.drain})
}

// advance lets the bubble's clock run for elapsed and its goroutines settle.
func advance(elapsed time.Duration) {
	time.Sleep(elapsed)
	synctest.Wait()
}

func TestDispatchWakesAKindWhenItsRetryComesDueThenReadsTheNextOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake, dispatch := newTimedDispatch(&recordingLogger{})
		defer dispatch.Stop()
		fake.pending = append(fake.pending, &pendingJob{
			kind: protocol.KindPDF, nextAttemptAt: fake.origin.Add(time.Minute), failAgainAfter: 5 * time.Minute,
		})

		dispatch.Start()
		advance(time.Minute + RetryTimerSlack)
		if want := []drainedAt{{protocol.KindPDF, 61 * time.Second}}; !reflect.DeepEqual(fake.drains(), want) {
			t.Fatalf("drained %v, want %v", fake.drains(), want)
		}

		// That retry failed again, five minutes out; the timer is re-read after the drain.
		advance(5*time.Minute + RetryTimerSlack)
		want := []drainedAt{{protocol.KindPDF, 61 * time.Second}, {protocol.KindPDF, 362 * time.Second}}
		if !reflect.DeepEqual(fake.drains(), want) {
			t.Fatalf("drained %v, want %v", fake.drains(), want)
		}
	})
}

func TestDispatchKeepsOneTimerPerKindAtItsEarliestRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake, dispatch := newTimedDispatch(&recordingLogger{})
		defer dispatch.Stop()

		dispatch.ScheduleDispatch(protocol.KindVideo, fake.origin.Add(120*time.Second))
		dispatch.ScheduleDispatch(protocol.KindVideo, fake.origin.Add(30*time.Second))
		dispatch.ScheduleDispatch(protocol.KindVideo, fake.origin.Add(90*time.Second))
		dispatch.ScheduleDispatch(protocol.KindPDF, fake.origin.Add(45*time.Second))
		advance(200 * time.Second)

		want := []drainedAt{{protocol.KindVideo, 31 * time.Second}, {protocol.KindPDF, 46 * time.Second}}
		if !reflect.DeepEqual(fake.drains(), want) {
			t.Fatalf("drained %v, want %v", fake.drains(), want)
		}
	})
}

func TestDispatchDrainsARetryThatIsAlreadyDueAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake, dispatch := newTimedDispatch(&recordingLogger{})
		defer dispatch.Stop()

		dispatch.ScheduleDispatch(protocol.KindVideo, fake.origin.Add(-time.Hour))
		advance(0)

		if want := []drainedAt{{protocol.KindVideo, 0}}; !reflect.DeepEqual(fake.drains(), want) {
			t.Fatalf("drained %v, want %v", fake.drains(), want)
		}
	})
}

func TestDispatchDrainsRunnableWorkOnTheFirstSweepAndSweepsAgainWithoutWaitingForDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake, dispatch := newTimedDispatch(&recordingLogger{})
		defer dispatch.Stop()
		fake.neverEnds = true
		fake.pending = append(fake.pending, &pendingJob{kind: protocol.KindVideo, nextAttemptAt: fake.origin})

		dispatch.Start()
		advance(0)
		if want := []drainedAt{{protocol.KindVideo, 0}}; !reflect.DeepEqual(fake.drains(), want) {
			t.Fatalf("drained %v, want %v", fake.drains(), want)
		}

		advance(Interval)
		if fake.maintained() != 2 {
			t.Fatalf("swept %d times", fake.maintained())
		}
		want := []drainedAt{{protocol.KindVideo, 0}, {protocol.KindVideo, Interval}}
		if !reflect.DeepEqual(fake.drains(), want) {
			t.Fatalf("drained %v, want %v", fake.drains(), want)
		}
	})
}

func TestDispatchLogsAFailedSweepAndStillSweepsAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := &recordingLogger{}
		fake, dispatch := newTimedDispatch(logger)
		defer dispatch.Stop()
		fake.maintainError = errors.New("database unavailable")

		dispatch.Start()
		advance(Interval)

		if fake.maintained() != 2 {
			t.Fatalf("swept %d times", fake.maintained())
		}
		want := []logEntry{{telemetry.Error, protocol.Event{
			Event: "control.recovery.failed", Outcome: "failed", FailureCode: "service_unavailable",
		}}}
		if got := logger.recorded(); !reflect.DeepEqual(got, want) {
			t.Fatalf("logged %+v, want %+v", got, want)
		}
	})
}

func TestDispatchLogsARetryItCouldNotReadAndLeavesItToTheNextSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := &recordingLogger{}
		fake, dispatch := newTimedDispatch(logger)
		defer dispatch.Stop()
		fake.nextError = errors.New("database unavailable")

		dispatch.ScheduleDispatch(protocol.KindVideo, fake.origin.Add(time.Minute))
		advance(time.Minute + RetryTimerSlack)

		if want := []drainedAt{{protocol.KindVideo, 61 * time.Second}}; !reflect.DeepEqual(fake.drains(), want) {
			t.Fatalf("drained %v, want %v", fake.drains(), want)
		}
		if entries := logger.recorded(); len(entries) != 1 || entries[0].event.Event != "control.recovery.failed" {
			t.Fatalf("logged %+v", entries)
		}
	})
}

func TestStopClearsTheSweepAndEveryRetryTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := &recordingLogger{}
		fake, dispatch := newTimedDispatch(logger)

		dispatch.Start()
		advance(0)
		dispatch.ScheduleDispatch(protocol.KindVideo, fake.origin.Add(time.Minute))
		dispatch.Stop()
		dispatch.Dispatch(protocol.KindPDF)
		dispatch.ScheduleDispatch(protocol.KindPDF, fake.origin.Add(time.Minute))
		dispatch.Start()
		dispatch.Stop()
		advance(2 * Interval)

		if fake.maintained() != 1 {
			t.Fatalf("swept %d times", fake.maintained())
		}
		if drained := fake.drains(); len(drained) != 0 {
			t.Fatalf("drained %v", drained)
		}
		if entries := logger.recorded(); len(entries) != 0 {
			t.Fatalf("logged %+v", entries)
		}
	})
}

func TestStopReleasesARetryWaitingOnADrainInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake, dispatch := newTimedDispatch(&recordingLogger{})
		fake.neverEnds = true

		dispatch.ScheduleDispatch(protocol.KindVideo, fake.origin)
		advance(RetryTimerSlack)
		if len(fake.drains()) != 1 {
			t.Fatalf("drained %v", fake.drains())
		}

		// Stop returns although the drain never ends; the bubble fails the test
		// if the waiting goroutine were left behind.
		dispatch.Stop()
	})
}

func TestDispatchRequestsADrainNow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake, dispatch := newTimedDispatch(&recordingLogger{})
		defer dispatch.Stop()

		dispatch.Dispatch(protocol.KindPDF)

		if want := []drainedAt{{protocol.KindPDF, 0}}; !reflect.DeepEqual(fake.drains(), want) {
			t.Fatalf("drained %v, want %v", fake.drains(), want)
		}
	})
}

var _ Lifecycle = jobs.Lifecycle(nil)
