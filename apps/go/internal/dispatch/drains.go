package dispatch

import (
	"context"
	"sync"
	"time"

	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

// MaxWakesPerDrain ends a drain after this many wakes even while the Executor
// keeps answering `processed`, so no fault can wake it forever; the next sweep
// or submission starts a fresh drain.
const MaxWakesPerDrain = 500

// DrainResult says how a drain ended.
type DrainResult string

const (
	// DrainIdle means the Executor found no work.
	DrainIdle DrainResult = "idle"
	// DrainLimited means the wake limit was reached.
	DrainLimited DrainResult = "limited"
	// DrainFailed means a wake failed, or Control is shutting down.
	DrainFailed DrainResult = "failed"
)

// DrainOutcome is how a drain ended and how many wakes completed in it.
type DrainOutcome struct {
	Outcome DrainResult
	Wakes   int
}

// Run is one drain, in flight or finished. Every request that joined a drain
// holds the same Run.
type Run struct {
	done    chan struct{}
	outcome DrainOutcome
}

// Done is closed when the drain has ended.
func (run *Run) Done() <-chan struct{} { return run.done }

// Wait blocks until the drain has ended and returns how.
func (run *Run) Wait() DrainOutcome {
	<-run.done

	return run.outcome
}

func finishedRun(outcome DrainOutcome) *Run {
	run := &Run{done: make(chan struct{}), outcome: outcome}
	close(run.done)

	return run
}

// DrainsOptions configures NewDrains.
type DrainsOptions struct {
	Logger telemetry.Logger
	Wake   ExecutorWake
	// MaxWakes replaces MaxWakesPerDrain when it is positive.
	MaxWakes int
}

// Drains keeps one drain per Executor kind.
type Drains struct {
	logger   telemetry.Logger
	wake     ExecutorWake
	maxWakes int

	closing context.Context
	abort   context.CancelFunc
	loops   sync.WaitGroup

	mu             sync.Mutex
	inFlight       map[protocol.PreviewKind]*Run
	requestedAgain map[protocol.PreviewKind]bool
}

// NewDrains builds the drains. Nothing runs until Drain is called.
func NewDrains(options DrainsOptions) *Drains {
	maxWakes := options.MaxWakes
	if maxWakes <= 0 {
		maxWakes = MaxWakesPerDrain
	}

	closing, abort := context.WithCancel(context.Background())

	return &Drains{
		logger:         options.Logger,
		wake:           options.Wake,
		maxWakes:       maxWakes,
		closing:        closing,
		abort:          abort,
		inFlight:       map[protocol.PreviewKind]*Run{},
		requestedAgain: map[protocol.PreviewKind]bool{},
	}
}

// Drain keeps waking kind while its Executor answers `processed` and stops on
// `idle`. A request while that kind is already draining joins the drain in
// flight and makes it wake once more before it can stop, so a job submitted
// mid-drain is never left behind. It returns at once; a failure is logged here,
// once per drain.
func (drains *Drains) Drain(kind protocol.PreviewKind) *Run {
	drains.mu.Lock()
	defer drains.mu.Unlock()

	if current, draining := drains.inFlight[kind]; draining {
		drains.requestedAgain[kind] = true

		return current
	}
	if drains.closing.Err() != nil {
		return finishedRun(DrainOutcome{Outcome: DrainFailed})
	}

	run := &Run{done: make(chan struct{})}
	drains.inFlight[kind] = run
	drains.loops.Add(1)
	go drains.drainUntilIdle(kind, run)

	return run
}

// Close aborts wakes in flight and refuses new drains, as Control shuts down.
// It does not wait; Wait does.
func (drains *Drains) Close() {
	drains.mu.Lock()
	defer drains.mu.Unlock()

	drains.abort()
}

// Wait blocks until every drain has ended. After Close that takes as long as
// the wake function takes to notice its context ended.
func (drains *Drains) Wait() {
	drains.loops.Wait()
}

func (drains *Drains) wakeOnce(kind protocol.PreviewKind) (woken WakeOutcome) {
	defer func() {
		if recover() != nil {
			woken = WakeOutcome{Fault: WakeFault{ErrorType: ErrorTypePanic}}
		}
	}()

	return drains.wake(drains.closing, kind)
}

func failureEvent(kind protocol.PreviewKind, fault WakeFault, attempts int) protocol.Event {
	count := int64(attempts)
	event := protocol.Event{
		Event:       "control.dispatch.failed",
		Kind:        string(kind),
		Outcome:     "failed",
		FailureCode: "service_unavailable",
		Count:       &count,
	}
	if fault.ErrorType == "" {
		event.HTTPStatusCode = fault.Status
	} else {
		event.ErrorType = fault.ErrorType
	}

	return event
}

func delegatedEvent(kind protocol.PreviewKind, woken WakeOutcome, elapsed time.Duration) protocol.Event {
	outcome := "idle"
	if woken.Result == protocol.ResultProcessed {
		outcome = "ready"
	}
	duration := elapsed.Round(time.Millisecond).Milliseconds()
	count := int64(woken.Attempts)

	return protocol.Event{
		Event:      "control.executor.delegated",
		Kind:       string(kind),
		Outcome:    outcome,
		DurationMs: &duration,
		Count:      &count,
	}
}

// finish ends a drain. The entry leaves inFlight before the Run is marked
// done, so a request that arrives after a drain ended always starts a new one.
func (drains *Drains) finish(kind protocol.PreviewKind, run *Run, outcome DrainOutcome) {
	drains.mu.Lock()
	delete(drains.inFlight, kind)
	delete(drains.requestedAgain, kind)
	drains.mu.Unlock()

	run.outcome = outcome
	close(run.done)
}

// stopIfUnrequested ends an idle drain unless a request joined it since its
// last wake began. The check and the removal from inFlight are one step under
// the lock, so a request can only join a drain that will still wake again.
func (drains *Drains) stopIfUnrequested(kind protocol.PreviewKind) bool {
	drains.mu.Lock()
	defer drains.mu.Unlock()

	if drains.requestedAgain[kind] {
		return false
	}
	delete(drains.inFlight, kind)

	return true
}

func (drains *Drains) drainUntilIdle(kind protocol.PreviewKind, run *Run) {
	defer drains.loops.Done()

	wakes := 0
	for wakes < drains.maxWakes {
		drains.mu.Lock()
		delete(drains.requestedAgain, kind)
		drains.mu.Unlock()

		startedAt := time.Now()
		woken := drains.wakeOnce(kind)
		if !woken.Completed {
			if drains.closing.Err() == nil {
				drains.logger.Emit(telemetry.Error, failureEvent(kind, woken.Fault, woken.Attempts))
			}
			drains.finish(kind, run, DrainOutcome{Outcome: DrainFailed, Wakes: wakes})

			return
		}

		wakes++
		drains.logger.Emit(telemetry.Info, delegatedEvent(kind, woken, time.Since(startedAt)))

		if woken.Result == protocol.ResultIdle && drains.stopIfUnrequested(kind) {
			run.outcome = DrainOutcome{Outcome: DrainIdle, Wakes: wakes}
			close(run.done)

			return
		}
	}

	drains.finish(kind, run, DrainOutcome{Outcome: DrainLimited, Wakes: wakes})
}
