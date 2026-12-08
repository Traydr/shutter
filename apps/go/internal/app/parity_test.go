package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"shutter/internal/control"
	"shutter/internal/database/dbtest"
	"shutter/internal/dispatch"
	"shutter/internal/parity"
)

// scenarioClock is the one clock every app of the scenario reads.
type scenarioClock struct {
	mutex   sync.Mutex
	instant time.Time
}

func (clock *scenarioClock) now() time.Time {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()

	return clock.instant
}

func (clock *scenarioClock) set(instant time.Time) {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()

	clock.instant = instant
}

// unreachable fails every request the way a refused connection does.
type unreachable struct{}

var errUnreachable = errors.New("the scenario lets nothing reach Cloudflare or the Edge")

func (unreachable) Do(*http.Request) (*http.Response, error) { return nil, errUnreachable }

// idleWake answers every Executor wake as idle without a network call.
func idleWake(context.Context, string, string) (dispatch.WakeReply, error) {
	return dispatch.WakeReply{Status: http.StatusOK, Body: `{"result":"idle"}`}, nil
}

// serveScenarioApp builds one app of the scenario and serves it with the
// server the service itself starts, limits included. It returns the address
// and a function that waits for the work a request left running.
func serveScenarioApp(t *testing.T, scenario parity.Scenario, name string, clock *scenarioClock) (address string, settle func()) {
	t.Helper()

	dependencies := Dependencies{
		Logger:      &recordingLogger{},
		Now:         clock.now,
		WakeRequest: idleWake,
		HTTP:        unreachable{},
	}

	databaseURL := ""
	if _, usesDatabase := scenario.Config.Apps[name].Environment[scenario.Config.DatabaseVariable]; usesDatabase {
		pool := dbtest.New(t)
		dependencies.Pool = pool
		databaseURL = pool.Config().ConnString()
	}

	environment, err := scenario.Config.Environment(name, databaseURL)
	if err != nil {
		t.Fatal(err)
	}

	runtime, err := Build(loadEnv(t, environment), dependencies)
	if err != nil {
		t.Fatalf("build the %s app: %v", name, err)
	}
	t.Cleanup(func() { _ = runtime.Close() })

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := control.NewServer(runtime.Handler(), 0)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	return listener.Addr().String(), func() {
		if runtime.postgres != nil {
			runtime.postgres.Wait()
		}
	}
}

// TestGoControlAnswersTheRecordedNodeScenario replays every request the Node
// Control answered when the scenario was recorded and requires the same
// status, headers, and body bytes from this service.
func TestGoControlAnswersTheRecordedNodeScenario(t *testing.T) {
	scenario, err := parity.Load("../parity/testdata/scenario.json")
	if err != nil {
		t.Fatal(err)
	}

	clock := &scenarioClock{instant: scenario.Config.StartsAt}
	addresses := map[string]string{}
	settles := []func(){}
	for name := range scenario.Config.Apps {
		address, settle := serveScenarioApp(t, scenario, name, clock)
		addresses[name] = address
		settles = append(settles, settle)
	}

	report, err := scenario.Run(parity.Harness{
		Addresses: addresses,
		SetTime:   clock.set,
		Settle: func() {
			for _, settle := range settles {
				settle()
			}
		},
		Skip: deliberateDeviations,
	})
	if err != nil {
		t.Fatalf("the scenario could not be replayed: %v", err)
	}
	for _, mismatch := range report.Mismatches {
		t.Errorf("%s", mismatch)
	}

	// A replay that sent nothing would also report no mismatch.
	if sent := report.Replayed + len(report.Skipped); sent != len(scenario.Steps) || report.Replayed == 0 {
		t.Fatalf("replayed %d and skipped %d of %d steps", report.Replayed, len(report.Skipped), len(scenario.Steps))
	}
	t.Logf("replayed %d steps, skipped %d", report.Replayed, len(report.Skipped))
}

// deliberateDeviations names the recorded steps this service answers
// differently on purpose, each with the reason.
var deliberateDeviations = map[string]string{}
