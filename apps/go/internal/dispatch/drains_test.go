package dispatch

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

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

func completed(result protocol.InvocationResult, attempts int) WakeOutcome {
	return WakeOutcome{Completed: true, Result: result, Attempts: attempts}
}

// answering is a wake that answers from a list, then `idle`.
type answering struct {
	mu      sync.Mutex
	answers []WakeOutcome
	calls   int
}

func (wake *answering) wake(context.Context, protocol.PreviewKind) WakeOutcome {
	wake.mu.Lock()
	defer wake.mu.Unlock()

	wake.calls++
	if len(wake.answers) == 0 {
		return completed(protocol.ResultIdle, 1)
	}
	next := wake.answers[0]
	wake.answers = wake.answers[1:]

	return next
}

type pendingWake struct {
	kind   protocol.PreviewKind
	ctx    context.Context
	settle chan WakeOutcome
}

// controlled is a wake whose answers the test releases one at a time. Its
// tests run in a synctest bubble, where synctest.Wait returns once every wake
// in flight has registered here.
type controlled struct {
	mu      sync.Mutex
	pending []*pendingWake
	started int
}

func (wake *controlled) wake(ctx context.Context, kind protocol.PreviewKind) WakeOutcome {
	waiting := &pendingWake{kind: kind, ctx: ctx, settle: make(chan WakeOutcome)}
	wake.mu.Lock()
	wake.pending = append(wake.pending, waiting)
	wake.started++
	wake.mu.Unlock()

	return <-waiting.settle
}

func (wake *controlled) kinds() []protocol.PreviewKind {
	wake.mu.Lock()
	defer wake.mu.Unlock()

	kinds := []protocol.PreviewKind{}
	for _, waiting := range wake.pending {
		kinds = append(kinds, waiting.kind)
	}

	return kinds
}

// take removes the pending wake at index once the drains have settled.
func (wake *controlled) take(t *testing.T, index int) *pendingWake {
	t.Helper()
	synctest.Wait()

	wake.mu.Lock()
	defer wake.mu.Unlock()

	if index >= len(wake.pending) {
		t.Fatalf("no wake is pending at %d", index)
	}
	waiting := wake.pending[index]
	wake.pending = append(wake.pending[:index], wake.pending[index+1:]...)

	return waiting
}

func (wake *controlled) answer(t *testing.T, outcome WakeOutcome) {
	t.Helper()
	wake.take(t, 0).settle <- outcome
}

func TestDrainKeepsWakingWhileTheExecutorProcessesJobsAndStopsWhenItIsIdle(t *testing.T) {
	logger := &recordingLogger{}
	wake := &answering{answers: []WakeOutcome{
		completed(protocol.ResultProcessed, 3), completed(protocol.ResultProcessed, 1), completed(protocol.ResultIdle, 1),
	}}
	drains := NewDrains(DrainsOptions{Logger: logger, Wake: wake.wake})

	if got, want := drains.Drain(protocol.KindVideo).Wait(), (DrainOutcome{Outcome: DrainIdle, Wakes: 3}); got != want {
		t.Fatalf("drain = %+v, want %+v", got, want)
	}
	drains.Wait()

	if wake.calls != 3 {
		t.Fatalf("woke %d times", wake.calls)
	}

	type logged struct {
		level   telemetry.Level
		name    string
		kind    string
		outcome string
		count   int64
		timed   bool
	}
	got := []logged{}
	for _, entry := range logger.recorded() {
		got = append(got, logged{
			level: entry.level, name: entry.event.Event, kind: entry.event.Kind, outcome: entry.event.Outcome,
			count: *entry.event.Count, timed: entry.event.DurationMs != nil && *entry.event.DurationMs >= 0,
		})
	}
	want := []logged{
		{telemetry.Info, "control.executor.delegated", "video", "ready", 3, true},
		{telemetry.Info, "control.executor.delegated", "video", "ready", 1, true},
		{telemetry.Info, "control.executor.delegated", "video", "idle", 1, true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("logged %+v, want %+v", got, want)
	}
}

func TestDrainCoalescesRequestsIntoTheDrainInFlightAndWakesOnceMoreForThem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wake := &controlled{}
		drains := NewDrains(DrainsOptions{Logger: &recordingLogger{}, Wake: wake.wake})

		first := drains.Drain(protocol.KindPDF)
		synctest.Wait()
		for range 5 {
			if drains.Drain(protocol.KindPDF) != first {
				t.Fatal("a request during a drain did not join it")
			}
		}

		// The first wake's claim may have run before those submissions
		// committed, so its `idle` cannot end the drain.
		wake.answer(t, completed(protocol.ResultIdle, 1))
		wake.answer(t, completed(protocol.ResultIdle, 1))

		if got, want := first.Wait(), (DrainOutcome{Outcome: DrainIdle, Wakes: 2}); got != want {
			t.Fatalf("drain = %+v, want %+v", got, want)
		}
		synctest.Wait()
		if pending := wake.kinds(); len(pending) != 0 {
			t.Fatalf("wakes still pending: %v", pending)
		}
	})
}

func TestDrainWakesAgainForARequestThatArrivesDuringItsLastWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wake := &controlled{}
		drains := NewDrains(DrainsOptions{Logger: &recordingLogger{}, Wake: wake.wake})

		first := drains.Drain(protocol.KindVideo)
		wake.answer(t, completed(protocol.ResultProcessed, 1))
		synctest.Wait()
		// A request during the second wake is not covered by the first join.
		if drains.Drain(protocol.KindVideo) != first {
			t.Fatal("a request during a drain did not join it")
		}
		wake.answer(t, completed(protocol.ResultIdle, 1))
		wake.answer(t, completed(protocol.ResultIdle, 1))

		if got, want := first.Wait(), (DrainOutcome{Outcome: DrainIdle, Wakes: 3}); got != want {
			t.Fatalf("drain = %+v, want %+v", got, want)
		}
	})
}

func TestDrainStartsAFreshDrainForARequestAfterTheLastOneEnded(t *testing.T) {
	wake := &answering{}
	drains := NewDrains(DrainsOptions{Logger: &recordingLogger{}, Wake: wake.wake})

	first := drains.Drain(protocol.KindVideo)
	first.Wait()
	second := drains.Drain(protocol.KindVideo)
	second.Wait()

	if first == second || wake.calls != 2 {
		t.Fatalf("woke %d times across two drains", wake.calls)
	}
}

func TestDrainEndsAtItsWakeLimit(t *testing.T) {
	wake := &answering{}
	for range 10 {
		wake.answers = append(wake.answers, completed(protocol.ResultProcessed, 1))
	}
	drains := NewDrains(DrainsOptions{Logger: &recordingLogger{}, Wake: wake.wake, MaxWakes: 3})

	if got, want := drains.Drain(protocol.KindVideo).Wait(), (DrainOutcome{Outcome: DrainLimited, Wakes: 3}); got != want {
		t.Fatalf("drain = %+v, want %+v", got, want)
	}
	if wake.calls != 3 {
		t.Fatalf("woke %d times", wake.calls)
	}
}

func TestDrainLogsAFailedDrainOnceWithWhatTheLastAttemptSaw(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := &recordingLogger{}
		wake := &controlled{}
		drains := NewDrains(DrainsOptions{Logger: logger, Wake: wake.wake})

		first := drains.Drain(protocol.KindVideo)
		synctest.Wait()
		second := drains.Drain(protocol.KindVideo)
		wake.answer(t, WakeOutcome{Fault: WakeFault{Status: 502}, Attempts: 6})

		for _, run := range []*Run{first, second} {
			if got, want := run.Wait(), (DrainOutcome{Outcome: DrainFailed}); got != want {
				t.Fatalf("drain = %+v, want %+v", got, want)
			}
		}

		count := int64(6)
		want := []logEntry{{
			level: telemetry.Error,
			event: protocol.Event{
				Event:          "control.dispatch.failed",
				Kind:           "video",
				Outcome:        "failed",
				FailureCode:    "service_unavailable",
				Count:          &count,
				HTTPStatusCode: 502,
			},
		}}
		if got := logger.recorded(); !reflect.DeepEqual(got, want) {
			t.Fatalf("logged %+v, want %+v", got, want)
		}
	})
}

func TestDrainTreatsAWakeThatPanicsAsAFailedDrain(t *testing.T) {
	logger := &recordingLogger{}
	drains := NewDrains(DrainsOptions{Logger: logger, Wake: func(context.Context, protocol.PreviewKind) WakeOutcome {
		panic("unexpected")
	}})

	if got, want := drains.Drain(protocol.KindPDF).Wait(), (DrainOutcome{Outcome: DrainFailed}); got != want {
		t.Fatalf("drain = %+v, want %+v", got, want)
	}

	entries := logger.recorded()
	if len(entries) != 1 || entries[0].event.Event != "control.dispatch.failed" || entries[0].event.ErrorType != ErrorTypePanic {
		t.Fatalf("logged %+v", entries)
	}
	if entries[0].event.HTTPStatusCode != 0 || *entries[0].event.Count != 0 {
		t.Fatalf("logged %+v", entries[0].event)
	}
}

func TestDrainsEachExecutorKindIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wake := &controlled{}
		drains := NewDrains(DrainsOptions{Logger: &recordingLogger{}, Wake: wake.wake})

		video := drains.Drain(protocol.KindVideo)
		synctest.Wait()
		pdf := drains.Drain(protocol.KindPDF)
		synctest.Wait()
		if got, want := wake.kinds(), []protocol.PreviewKind{protocol.KindVideo, protocol.KindPDF}; !reflect.DeepEqual(got, want) {
			t.Fatalf("pending %v, want %v", got, want)
		}

		wake.take(t, 1).settle <- completed(protocol.ResultIdle, 1)
		if got, want := pdf.Wait(), (DrainOutcome{Outcome: DrainIdle, Wakes: 1}); got != want {
			t.Fatalf("pdf drain = %+v, want %+v", got, want)
		}
		synctest.Wait()
		if got, want := wake.kinds(), []protocol.PreviewKind{protocol.KindVideo}; !reflect.DeepEqual(got, want) {
			t.Fatalf("pending %v, want %v", got, want)
		}

		wake.answer(t, completed(protocol.ResultIdle, 1))
		if got, want := video.Wait(), (DrainOutcome{Outcome: DrainIdle, Wakes: 1}); got != want {
			t.Fatalf("video drain = %+v, want %+v", got, want)
		}
	})
}

func TestCloseAbortsWakesInFlightQuietlyAndRefusesNewDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := &recordingLogger{}
		wake := &controlled{}
		drains := NewDrains(DrainsOptions{Logger: logger, Wake: wake.wake})

		draining := drains.Drain(protocol.KindVideo)
		waiting := wake.take(t, 0)
		if waiting.ctx.Err() != nil {
			t.Fatal("the wake's context ended before close")
		}

		drains.Close()
		if waiting.ctx.Err() == nil {
			t.Fatal("close did not abort the wake in flight")
		}
		waiting.settle <- WakeOutcome{Fault: WakeFault{ErrorType: ErrorTypeAborted}, Attempts: 1}

		if got, want := draining.Wait(), (DrainOutcome{Outcome: DrainFailed}); got != want {
			t.Fatalf("drain = %+v, want %+v", got, want)
		}
		if got, want := drains.Drain(protocol.KindVideo).Wait(), (DrainOutcome{Outcome: DrainFailed}); got != want {
			t.Fatalf("drain after close = %+v, want %+v", got, want)
		}
		drains.Wait()
		drains.Close()

		if wake.started != 1 {
			t.Fatalf("woke %d times", wake.started)
		}
		if entries := logger.recorded(); len(entries) != 0 {
			t.Fatalf("logged %+v", entries)
		}
	})
}

func TestCloseEndsADrainOfARealWakeWithinItsBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := &recordingLogger{}
		transport := newScripted(WakeReply{Status: 503})
		drains := NewDrains(DrainsOptions{
			Logger: logger,
			Wake: NewExecutorWake(
				map[protocol.PreviewKind]Endpoint{protocol.KindVideo: {BaseURL: "http://video.test:3000", Token: testToken}},
				transport.request,
				11*time.Minute,
			),
		})

		draining := drains.Drain(protocol.KindVideo)
		synctest.Wait()
		drains.Close()
		drains.Wait()

		if got, want := draining.Wait(), (DrainOutcome{Outcome: DrainFailed}); got != want {
			t.Fatalf("drain = %+v, want %+v", got, want)
		}
		if len(transport.sentAt) != 1 || len(logger.recorded()) != 0 {
			t.Fatalf("sent %d wakes and logged %d entries", len(transport.sentAt), len(logger.recorded()))
		}
	})
}
