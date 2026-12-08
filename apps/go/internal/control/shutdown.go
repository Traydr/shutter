package control

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

// Stopper is background work that stops at once: the recovery sweep and its
// retry timers.
type Stopper interface {
	Stop()
}

// Closer is something that finishes in its own time: the HTTP server draining
// its in-flight requests, the runtime releasing its connections.
type Closer interface {
	Close() error
}

// StopFunc adapts a function to Stopper.
type StopFunc func()

// Stop calls the function.
func (stop StopFunc) Stop() { stop() }

// CloseFunc adapts a function to Closer.
type CloseFunc func() error

// Close calls the function.
func (closeIt CloseFunc) Close() error { return closeIt() }

// The time shutdown waits for each stage before it moves on without it.
const (
	// CloseBudget bounds the wait for the HTTP drain, and again for the
	// runtime's release after it.
	CloseBudget = 3 * time.Second
	// FlushBudget bounds the wait for the log flush; it is a little longer
	// than the exporter's own timeout.
	FlushBudget = 5500 * time.Millisecond
	// ExitBudget bounds the whole shutdown. A stage that outlived its own
	// budget, such as a drain behind a request still streaming, is waited for
	// until then, because the process exits when the shutdown returns. The
	// Node service stayed alive on its open connections until the platform
	// killed it; this sits inside the 15 seconds Railway allows a draining
	// deployment, so the process still ends by itself.
	ExitBudget = 12 * time.Second
)

// ShutdownParts is what a shutdown stops, in the order it stops them.
type ShutdownParts struct {
	Logger telemetry.Logger
	// Recovery is stopped first, so no new work starts.
	Recovery Stopper
	// Server stops accepting requests and returns when the in-flight ones are done.
	Server Closer
	// Runtime releases the runtime's connections. It is closed only after
	// Server has drained, however long that takes.
	Runtime Closer
	// SetExitCode records a failure. It may be called after Run returns, by a
	// stage that outlived its budget, and from another goroutine.
	SetExitCode func(code int)
	// CloseBudget, FlushBudget, and ExitBudget default to the constants of the
	// same name.
	CloseBudget time.Duration
	FlushBudget time.Duration
	ExitBudget  time.Duration
}

// Shutdown stops Control once: background work, then HTTP, then the runtime's
// connections, then the log flush.
type Shutdown struct {
	parts ShutdownParts
	once  sync.Once
	done  chan struct{}
}

// NewShutdown prepares a shutdown of parts.
func NewShutdown(parts ShutdownParts) *Shutdown {
	if parts.CloseBudget == 0 {
		parts.CloseBudget = CloseBudget
	}
	if parts.FlushBudget == 0 {
		parts.FlushBudget = FlushBudget
	}
	if parts.ExitBudget == 0 {
		parts.ExitBudget = ExitBudget
	}

	return &Shutdown{parts: parts, done: make(chan struct{})}
}

// Run shuts down and returns when the shutdown is complete, or at the exit
// budget if a stage is still running then. Every call waits for the same one
// run. The caller exits the process next, which ends whatever is still running.
func (shutdown *Shutdown) Run() {
	shutdown.once.Do(func() {
		defer close(shutdown.done)
		shutdown.run()
	})
	<-shutdown.done
}

// OnSignal starts listening for SIGINT and SIGTERM and returns a function
// that blocks until one arrives, or ctx ends, and then shuts down. Call it
// before the server starts, so a signal that arrives during startup is not
// lost, and call the function it returns from main.
func (shutdown *Shutdown) OnSignal(ctx context.Context) (wait func()) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	return func() {
		select {
		case <-signals:
		case <-ctx.Done():
		}
		// A second signal during the shutdown ends the process the default way.
		signal.Stop(signals)
		shutdown.Run()
	}
}

// outcome is how a stage ended; err is a recovered panic's stand-in too.
type outcome struct {
	err       error
	errorType string
}

// start runs a stage on its own goroutine and delivers its outcome once.
func start(stage func() error) <-chan outcome {
	result := make(chan outcome, 1)
	go func() {
		defer func() {
			if recover() != nil {
				result <- outcome{err: errStagePanicked, errorType: ErrorTypePanic}
			}
		}()

		err := stage()
		result <- outcome{err: err, errorType: ErrorType(err)}
	}()

	return result
}

// within waits for a stage for at most budget. It reports false when the
// budget ran out first; the stage keeps running.
func within(result <-chan outcome, budget time.Duration) (outcome, bool) {
	timer := time.NewTimer(budget)
	defer timer.Stop()

	select {
	case ended := <-result:
		return ended, true
	case <-timer.C:
		return outcome{}, false
	}
}

func (shutdown *Shutdown) run() {
	parts := shutdown.parts
	began := time.Now()
	failed := false
	failNow := func(errorType string) {
		failed = true
		parts.Logger.Emit(telemetry.Error, protocol.Event{
			Event:       "control.service.failed",
			Outcome:     "failed",
			FailureCode: "service_unavailable",
			ErrorType:   errorType,
		})
	}
	// A stage that outlives its budget can still fail; that failure only marks the exit code.
	var late sync.WaitGroup
	failLate := func(result <-chan outcome) {
		late.Add(1)
		go func() {
			defer late.Done()

			if ended := <-result; ended.err != nil {
				parts.SetExitCode(1)
			}
		}()
	}

	parts.Logger.Emit(telemetry.Info, protocol.Event{Event: "control.service.stopping", Outcome: "accepted"})

	if stopped := <-start(func() error { parts.Recovery.Stop(); return nil }); stopped.err != nil {
		failNow(stopped.errorType)
	}

	// The runtime's connections are released only once HTTP has drained,
	// however long that takes: an in-flight request must never find a closed
	// pool. If the drain outlives its budget the release simply follows it
	// later, and a late failure still marks the exit code.
	drained := make(chan struct{})
	closing := start(func() error {
		defer close(drained)

		return parts.Server.Close()
	})
	releasing := start(func() error {
		<-drained

		return parts.Runtime.Close()
	})

	if closed, inTime := within(closing, parts.CloseBudget); !inTime {
		failLate(closing)
		failLate(releasing)
	} else {
		if closed.err != nil {
			failNow(closed.errorType)
		}
		if released, inTime := within(releasing, parts.CloseBudget); !inTime {
			failLate(releasing)
		} else if released.err != nil {
			failNow(released.errorType)
		}
	}

	// The flush gets no deadline of its own: the budget bounds the wait, and
	// the process exits when Run returns.
	flushing := start(func() error { return parts.Logger.Shutdown(context.Background()) })
	if flushed, inTime := within(flushing, parts.FlushBudget); !inTime {
		failLate(flushing)
	} else if flushed.err != nil {
		// The logger is gone, so this failure has nowhere to be logged.
		failed = true
	}

	if failed {
		parts.SetExitCode(1)
	}

	// The stages still running are the requests still being served and what
	// waits on them. They are given the rest of the exit budget.
	settled := make(chan struct{})
	go func() {
		late.Wait()
		close(settled)
	}()
	remaining := time.NewTimer(parts.ExitBudget - time.Since(began))
	defer remaining.Stop()

	select {
	case <-settled:
	case <-remaining.C:
	}
}
