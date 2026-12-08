// Package recovery decides when Control wakes Executors: at once for a
// submission, at `next_attempt_at` for a retry, and from a periodic sweep that
// expires overdue jobs, recovers expired leases, drains every kind with
// runnable work, and re-reads each kind's next retry from Postgres, whatever
// was missed.
package recovery

import (
	"context"
	"sync"
	"time"

	"shutter/internal/clock"
	"shutter/internal/jobs"
	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

const (
	// Interval is the pause between the end of one sweep and the start of the next.
	Interval = 5 * time.Minute
	// BatchSize is how many jobs one sweep expires, recovers, and counts as runnable.
	BatchSize = 100
	// RetryTimerSlack is how long after `next_attempt_at` a retry timer fires,
	// so the claim's clock is past it.
	RetryTimerSlack = time.Second
)

var previewKinds = []protocol.PreviewKind{protocol.KindVideo, protocol.KindPDF}

// Lifecycle is the part of the job ledger the sweep and the retry timers read.
// jobs.Lifecycle satisfies it.
type Lifecycle interface {
	Maintain(ctx context.Context, now time.Time, limit int) (jobs.Maintenance, error)
	NextAttemptAt(ctx context.Context, kind protocol.PreviewKind, after time.Time) (*time.Time, error)
}

// DrainFunc requests a drain of kind without waiting for it and returns a
// channel that is closed when that drain has ended. A request for a kind that
// is already draining joins that drain, and a drain logs its own failure.
type DrainFunc func(kind protocol.PreviewKind) <-chan struct{}

// Runtime is what the sweep and the timers run against.
type Runtime struct {
	Logger    telemetry.Logger
	Lifecycle Lifecycle
	Now       clock.Clock
	Drain     DrainFunc
}

// Result is what one sweep did and found.
type Result struct {
	ExpiredPendingJobs int64
	RecoveredLeases    int64
	RunnableJobs       int
	// DrainedKinds is every kind with a runnable job; a drain was requested for each.
	DrainedKinds []protocol.PreviewKind
}

// Requests is how the Job API and the sweep ask for drains.
type Requests interface {
	// Dispatch requests a drain of kind now.
	Dispatch(kind protocol.PreviewKind)
	// ScheduleDispatch requests a drain of kind once at has passed. Each kind
	// keeps one timer, for its earliest known retry; after that drain the timer
	// is re-read from Postgres.
	ScheduleDispatch(kind protocol.PreviewKind, at time.Time)
}

func hasKind(kinds []protocol.PreviewKind, wanted protocol.PreviewKind) bool {
	for _, kind := range kinds {
		if kind == wanted {
			return true
		}
	}

	return false
}

// RunSweep is one sweep. It requests drains without waiting for them, so a long
// drain never delays the next sweep's lease recovery and expiry, and one kind's
// failing Executor never holds back the other kind.
func RunSweep(ctx context.Context, runtime Runtime, requests Requests) (Result, error) {
	now := runtime.Now()
	maintenance, err := runtime.Lifecycle.Maintain(ctx, now, BatchSize)
	if err != nil {
		return Result{}, err
	}

	drainedKinds := []protocol.PreviewKind{}
	for _, kind := range previewKinds {
		if hasKind(maintenance.RunnableKinds, kind) {
			drainedKinds = append(drainedKinds, kind)
			requests.Dispatch(kind)
		}
	}

	for _, kind := range previewKinds {
		nextAttemptAt, err := runtime.Lifecycle.NextAttemptAt(ctx, kind, now)
		if err != nil {
			return Result{}, err
		}
		if nextAttemptAt != nil {
			requests.ScheduleDispatch(kind, *nextAttemptAt)
		}
	}

	result := Result{
		ExpiredPendingJobs: maintenance.ExpiredPendingJobs,
		RecoveredLeases:    maintenance.RecoveredLeases,
		RunnableJobs:       len(maintenance.RunnableKinds),
		DrainedKinds:       drainedKinds,
	}
	if count := int64(result.RunnableJobs) + result.RecoveredLeases + result.ExpiredPendingJobs; count > 0 {
		runtime.Logger.Emit(telemetry.Info, protocol.Event{Event: "control.recovery.completed", Count: &count})
	}

	return result, nil
}

type retryTimer struct {
	dueAt time.Time
	timer *time.Timer
}

// JobDispatch runs the sweep and the retry timers. It is safe for concurrent use.
type JobDispatch struct {
	runtime  Runtime
	interval time.Duration

	// running ends when Stop is called; every lifecycle call and every wait
	// this type makes ends with it.
	running context.Context
	stop    context.CancelFunc
	work    sync.WaitGroup

	mu          sync.Mutex
	started     bool
	stopped     bool
	retryTimers map[protocol.PreviewKind]*retryTimer
}

// NewJobDispatch builds a JobDispatch that sweeps every Interval once started.
func NewJobDispatch(runtime Runtime) *JobDispatch {
	return NewJobDispatchEvery(runtime, Interval)
}

// NewJobDispatchEvery is NewJobDispatch with its own sweep interval.
func NewJobDispatchEvery(runtime Runtime, interval time.Duration) *JobDispatch {
	running, stop := context.WithCancel(context.Background())

	return &JobDispatch{
		runtime:     runtime,
		interval:    interval,
		running:     running,
		stop:        stop,
		retryTimers: map[protocol.PreviewKind]*retryTimer{},
	}
}

func (dispatch *JobDispatch) reportFailure() {
	// A read cut short by Stop is not a failure of the ledger.
	if dispatch.running.Err() != nil {
		return
	}

	dispatch.runtime.Logger.Emit(telemetry.Error, protocol.Event{
		Event:       "control.recovery.failed",
		Outcome:     "failed",
		FailureCode: "service_unavailable",
	})
}

// Dispatch requests a drain of kind now.
func (dispatch *JobDispatch) Dispatch(kind protocol.PreviewKind) {
	dispatch.mu.Lock()
	stopped := dispatch.stopped
	dispatch.mu.Unlock()
	if stopped {
		return
	}

	dispatch.runtime.Drain(kind)
}

// ScheduleDispatch requests a drain of kind once at has passed. A kind keeps
// one timer, for its earliest known retry.
func (dispatch *JobDispatch) ScheduleDispatch(kind protocol.PreviewKind, at time.Time) {
	dispatch.mu.Lock()
	defer dispatch.mu.Unlock()

	if dispatch.stopped {
		return
	}

	dueAt := at.Add(RetryTimerSlack)
	if armed, exists := dispatch.retryTimers[kind]; exists {
		if !armed.dueAt.After(dueAt) {
			return
		}
		armed.timer.Stop()
	}

	entry := &retryTimer{dueAt: dueAt}
	entry.timer = time.AfterFunc(max(0, dueAt.Sub(dispatch.runtime.Now())), func() {
		dispatch.retryDue(kind, entry)
	})
	dispatch.retryTimers[kind] = entry
}

// retryDue drains a kind whose retry timer fired, then re-reads its next retry.
func (dispatch *JobDispatch) retryDue(kind protocol.PreviewKind, fired *retryTimer) {
	dispatch.mu.Lock()
	// A timer replaced or cleared just as it fired has nothing left to do.
	if dispatch.stopped || dispatch.retryTimers[kind] != fired {
		dispatch.mu.Unlock()

		return
	}
	delete(dispatch.retryTimers, kind)
	dispatch.work.Add(1)
	dispatch.mu.Unlock()
	defer dispatch.work.Done()

	select {
	case <-dispatch.runtime.Drain(kind):
	case <-dispatch.running.Done():
		return
	}

	nextAttemptAt, err := dispatch.runtime.Lifecycle.NextAttemptAt(dispatch.running, kind, dispatch.runtime.Now())
	if err != nil {
		// The next sweep reads it again.
		dispatch.reportFailure()

		return
	}
	if nextAttemptAt != nil {
		dispatch.ScheduleDispatch(kind, *nextAttemptAt)
	}
}

func (dispatch *JobDispatch) sweepUntilStopped() {
	defer dispatch.work.Done()

	for {
		if _, err := RunSweep(dispatch.running, dispatch.runtime, dispatch); err != nil {
			dispatch.reportFailure()
		}

		pause := time.NewTimer(dispatch.interval)
		select {
		case <-pause.C:
		case <-dispatch.running.Done():
			pause.Stop()

			return
		}
	}
}

// Start runs the first sweep now, and the next one an interval after each
// finishes. Starting twice, or after Stop, does nothing.
func (dispatch *JobDispatch) Start() {
	dispatch.mu.Lock()
	defer dispatch.mu.Unlock()

	if dispatch.started || dispatch.stopped {
		return
	}
	dispatch.started = true
	dispatch.work.Add(1)
	go dispatch.sweepUntilStopped()
}

// Stop clears the sweep and every retry timer, ends a sweep or a re-read in
// flight, and returns once none of this type's goroutines is left. Drains in
// flight belong to whoever runs them. Stopping twice is safe.
func (dispatch *JobDispatch) Stop() {
	dispatch.mu.Lock()
	dispatch.stopped = true
	dispatch.stop()
	for kind, armed := range dispatch.retryTimers {
		armed.timer.Stop()
		delete(dispatch.retryTimers, kind)
	}
	dispatch.mu.Unlock()

	dispatch.work.Wait()
}
