package control

import (
	"context"
	"errors"
	"os"
	"reflect"
	"sync"
	"syscall"
	"testing"
	"time"

	"shutter/internal/telemetry"
)

// journal records what a shutdown did, in order, from any goroutine.
type journal struct {
	mutex     sync.Mutex
	calls     []string
	exitCodes []int
}

func (log *journal) note(call string) {
	log.mutex.Lock()
	defer log.mutex.Unlock()

	log.calls = append(log.calls, call)
}

func (log *journal) setExitCode(code int) {
	log.mutex.Lock()
	defer log.mutex.Unlock()

	log.exitCodes = append(log.exitCodes, code)
}

func (log *journal) snapshot() ([]string, []int) {
	log.mutex.Lock()
	defer log.mutex.Unlock()

	return append([]string{}, log.calls...), append([]int{}, log.exitCodes...)
}

// eventually waits for a condition a late stage brings about.
func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

type typedError struct{}

func (typedError) Error() string { return "sentinel-secret-error-message" }

func parts(log *journal, logger *recordingLogger) ShutdownParts {
	logger.flush = func(context.Context) error {
		log.note("logger.shutdown")

		return nil
	}

	return ShutdownParts{
		Logger:      logger,
		Recovery:    StopFunc(func() { log.note("recovery.stop") }),
		Server:      CloseFunc(func() error { log.note("server.close"); return nil }),
		Runtime:     CloseFunc(func() error { log.note("runtime.close"); return nil }),
		SetExitCode: log.setExitCode,
		// Generous, so a loaded machine cannot time out a stage that is meant
		// to finish; a test of a stage that hangs shortens its own budget.
		CloseBudget: 30 * time.Second,
		FlushBudget: 30 * time.Second,
		ExitBudget:  60 * time.Second,
	}
}

const shortBudget = 20 * time.Millisecond

func failures(logger *recordingLogger) []string {
	types := []string{}
	for _, logged := range logger.all() {
		if logged.event.Event == "control.service.failed" {
			types = append(types, logged.event.ErrorType)
		}
	}

	return types
}

func TestShutdownStopsWorkThenHTTPThenTheRuntimeThenFlushes(t *testing.T) {
	log, logger := &journal{}, &recordingLogger{}
	shutdown := NewShutdown(parts(log, logger))

	shutdown.Run()

	calls, exitCodes := log.snapshot()
	if !reflect.DeepEqual(calls, []string{"recovery.stop", "server.close", "runtime.close", "logger.shutdown"}) {
		t.Errorf("calls %v", calls)
	}
	if len(exitCodes) != 0 {
		t.Errorf("a clean shutdown set exit code %v", exitCodes)
	}

	events := logger.all()
	if len(events) != 1 || events[0].level != telemetry.Info || events[0].event.Event != "control.service.stopping" || events[0].event.Outcome != "accepted" {
		t.Errorf("events %+v", events)
	}
}

func TestShutdownRunsOnceHoweverOftenItIsAsked(t *testing.T) {
	log, logger := &journal{}, &recordingLogger{}
	shutdown := NewShutdown(parts(log, logger))

	var waiting sync.WaitGroup
	for range 4 {
		waiting.Add(1)
		go func() {
			defer waiting.Done()
			shutdown.Run()
		}()
	}
	waiting.Wait()
	shutdown.Run()

	if calls, _ := log.snapshot(); len(calls) != 4 {
		t.Errorf("calls %v", calls)
	}
}

func TestShutdownNeverReleasesTheRuntimeBeneathAServerThatHasNotDrained(t *testing.T) {
	log, logger := &journal{}, &recordingLogger{}
	shutdownParts := parts(log, logger)
	shutdownParts.CloseBudget = shortBudget
	shutdownParts.ExitBudget = 2 * shortBudget
	drained := make(chan struct{})
	shutdownParts.Server = CloseFunc(func() error {
		<-drained

		return nil
	})
	shutdown := NewShutdown(shutdownParts)

	shutdown.Run()

	// The drain outlived its budget and the exit budget: the flush still
	// happens, exactly once.
	calls, exitCodes := log.snapshot()
	if !reflect.DeepEqual(calls, []string{"recovery.stop", "logger.shutdown"}) {
		t.Errorf("calls %v", calls)
	}
	if len(exitCodes) != 0 {
		t.Errorf("a slow drain set exit code %v", exitCodes)
	}

	// Once the drain completes, however late, the runtime is released.
	close(drained)
	eventually(t, "the late release", func() bool {
		calls, _ := log.snapshot()

		return len(calls) == 3 && calls[2] == "runtime.close"
	})
}

func TestShutdownWaitsForARequestStillBeingServedBeforeItReturns(t *testing.T) {
	log, logger := &journal{}, &recordingLogger{}
	shutdownParts := parts(log, logger)
	shutdownParts.CloseBudget = shortBudget
	finish := make(chan struct{})
	shutdownParts.Server = CloseFunc(func() error {
		<-finish
		log.note("server.close")

		return nil
	})
	shutdownParts.Runtime = CloseFunc(func() error {
		log.note("runtime.close")

		return typedError{}
	})
	shutdown := NewShutdown(shutdownParts)

	returned := make(chan struct{})
	go func() {
		shutdown.Run()
		close(returned)
	}()

	// The drain has outlived its budget and the logs are flushed, but the
	// process must not exit beneath the request: Run has not returned.
	eventually(t, "the flush", func() bool {
		calls, _ := log.snapshot()

		return len(calls) == 2 && calls[1] == "logger.shutdown"
	})
	select {
	case <-returned:
		t.Fatal("the shutdown returned with a request still being served")
	case <-time.After(5 * shortBudget):
	}

	// When the request ends, the runtime is released and Run returns with
	// the late failure already on the exit code.
	close(finish)
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the shutdown did not return after the drain")
	}
	calls, exitCodes := log.snapshot()
	if !reflect.DeepEqual(calls, []string{"recovery.stop", "logger.shutdown", "server.close", "runtime.close"}) {
		t.Errorf("calls %v", calls)
	}
	if !reflect.DeepEqual(exitCodes, []int{1}) {
		t.Errorf("exit codes %v", exitCodes)
	}
}

func TestShutdownReportsAFailedRelease(t *testing.T) {
	log, logger := &journal{}, &recordingLogger{}
	shutdownParts := parts(log, logger)
	shutdownParts.Runtime = CloseFunc(func() error {
		log.note("runtime.close")

		return typedError{}
	})

	NewShutdown(shutdownParts).Run()

	calls, exitCodes := log.snapshot()
	if !reflect.DeepEqual(calls, []string{"recovery.stop", "server.close", "runtime.close", "logger.shutdown"}) {
		t.Errorf("calls %v", calls)
	}
	if !reflect.DeepEqual(failures(logger), []string{"control.typedError"}) {
		t.Errorf("failures %v", failures(logger))
	}
	if !reflect.DeepEqual(exitCodes, []int{1}) {
		t.Errorf("exit codes %v", exitCodes)
	}

	failed := logger.last(t, "control.service.failed")
	if failed.level != telemetry.Error || failed.event.Outcome != "failed" || failed.event.FailureCode != "service_unavailable" {
		t.Errorf("event %+v", failed)
	}
}

func TestShutdownCarriesOnPastAFailedStage(t *testing.T) {
	log, logger := &journal{}, &recordingLogger{}
	shutdownParts := parts(log, logger)
	shutdownParts.Recovery = StopFunc(func() { panic("sentinel-secret-panic-message") })
	shutdownParts.Server = CloseFunc(func() error {
		log.note("server.close")

		return errors.New("sentinel-secret-error-message")
	})

	NewShutdown(shutdownParts).Run()

	calls, exitCodes := log.snapshot()
	if !reflect.DeepEqual(calls, []string{"server.close", "runtime.close", "logger.shutdown"}) {
		t.Errorf("calls %v", calls)
	}
	if !reflect.DeepEqual(failures(logger), []string{ErrorTypePanic, "errors.errorString"}) {
		t.Errorf("failures %v", failures(logger))
	}
	if !reflect.DeepEqual(exitCodes, []int{1}) {
		t.Errorf("exit codes %v", exitCodes)
	}
}

func TestShutdownMarksAFailedFlushWithoutLoggingIt(t *testing.T) {
	log, logger := &journal{}, &recordingLogger{}
	shutdownParts := parts(log, logger)
	logger.flush = func(context.Context) error { return typedError{} }

	NewShutdown(shutdownParts).Run()

	if _, exitCodes := log.snapshot(); !reflect.DeepEqual(exitCodes, []int{1}) {
		t.Errorf("exit codes %v", exitCodes)
	}
	if logged := failures(logger); len(logged) != 0 {
		t.Errorf("a failed flush was logged to the logger that failed: %v", logged)
	}
}

func TestShutdownMarksALateFailureOnTheExitCode(t *testing.T) {
	log, logger := &journal{}, &recordingLogger{}
	shutdownParts := parts(log, logger)
	shutdownParts.FlushBudget = shortBudget
	shutdownParts.ExitBudget = 2 * shortBudget
	release := make(chan struct{})
	logger.flush = func(context.Context) error {
		<-release

		return typedError{}
	}
	shutdown := NewShutdown(shutdownParts)

	shutdown.Run()
	if _, exitCodes := log.snapshot(); len(exitCodes) != 0 {
		t.Fatalf("a flush still running set exit code %v", exitCodes)
	}

	close(release)
	eventually(t, "the late exit code", func() bool {
		_, exitCodes := log.snapshot()

		return reflect.DeepEqual(exitCodes, []int{1})
	})
}

func TestShutdownRunsOnASignal(t *testing.T) {
	log, logger := &journal{}, &recordingLogger{}
	wait := NewShutdown(parts(log, logger)).OnSignal(context.Background())

	// The handler is registered, so the signal reaches it rather than ending the test.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	wait()

	if calls, _ := log.snapshot(); len(calls) != 4 {
		t.Errorf("calls %v", calls)
	}
}

func TestShutdownRunsWhenItsContextEnds(t *testing.T) {
	log, logger := &journal{}, &recordingLogger{}
	ctx, cancel := context.WithCancel(context.Background())
	wait := NewShutdown(parts(log, logger)).OnSignal(ctx)

	cancel()
	wait()

	if calls, _ := log.snapshot(); len(calls) != 4 {
		t.Errorf("calls %v", calls)
	}
}

func TestShutdownBudgetsDefaultToTheServiceBudgets(t *testing.T) {
	shutdown := NewShutdown(ShutdownParts{})
	if shutdown.parts.CloseBudget != 3*time.Second || shutdown.parts.FlushBudget != 5500*time.Millisecond || shutdown.parts.ExitBudget != 12*time.Second {
		t.Errorf("budgets %v, %v, and %v", shutdown.parts.CloseBudget, shutdown.parts.FlushBudget, shutdown.parts.ExitBudget)
	}
}
