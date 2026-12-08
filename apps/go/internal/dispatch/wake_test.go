package dispatch

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"shutter/internal/protocol"
)

const testToken = "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"

// The wake replies of the protocol's Executor wake fixture (EXECUTOR_WAKE_FIXTURE).
const (
	processedReply = `{"result":"processed"}`
	idleReply      = `{"result":"idle"}`
)

var malformedReplies = []string{`{"result":"busy"}`, `{}`, `"processed"`, `processed`}

type sentWake struct {
	url   string
	token string
}

// scripted is a wake transport that answers from a script, recording when each
// attempt was sent. The last entry answers every later attempt.
type scripted struct {
	script  []any
	started time.Time
	sentAt  []time.Duration
	sent    []sentWake
}

func newScripted(script ...any) *scripted {
	return &scripted{script: script, started: time.Now()}
}

func (transport *scripted) request(_ context.Context, wakeURL string, token string) (WakeReply, error) {
	transport.sentAt = append(transport.sentAt, time.Since(transport.started))
	transport.sent = append(transport.sent, sentWake{url: wakeURL, token: token})

	next := transport.script[min(len(transport.sentAt), len(transport.script))-1]
	if err, failed := next.(error); failed {
		return WakeReply{}, err
	}

	return next.(WakeReply), nil
}

func targetFor(request WakeRequest) WakeTarget {
	return WakeTarget{BaseURL: "http://executor.test:3000", Token: testToken, Request: request, Timeout: time.Minute}
}

func seconds(values ...int) []time.Duration {
	out := make([]time.Duration, len(values))
	for index, value := range values {
		out[index] = time.Duration(value) * time.Second
	}

	return out
}

func TestWakePostsAndReadsWhatTheInvocationDid(t *testing.T) {
	transport := newScripted(WakeReply{Status: 200, Body: processedReply})

	woken := Wake(context.Background(), targetFor(transport.request))

	if want := (WakeOutcome{Completed: true, Result: protocol.ResultProcessed, Attempts: 1}); woken != want {
		t.Fatalf("woken = %+v, want %+v", woken, want)
	}
	want := []sentWake{{url: "http://executor.test:3000/internal/v1/run-once", token: testToken}}
	if !reflect.DeepEqual(transport.sent, want) {
		t.Fatalf("sent = %+v, want %+v", transport.sent, want)
	}
}

func TestWakeRouteReplacesTheBasePath(t *testing.T) {
	for base, want := range map[string]string{
		"http://executor.test:3000":         "http://executor.test:3000/internal/v1/run-once",
		"http://executor.test:3000/":        "http://executor.test:3000/internal/v1/run-once",
		"https://executor.test/nested/path": "https://executor.test/internal/v1/run-once",
		"http://executor.test/a?b=c":        "http://executor.test/internal/v1/run-once",
	} {
		if got, ok := wakeURL(base); !ok || got != want {
			t.Errorf("wakeURL(%q) = %q, %v; want %q", base, got, ok, want)
		}
	}
}

func TestWakeRefusesABaseURLItCannotRead(t *testing.T) {
	transport := newScripted(WakeReply{Status: 200, Body: idleReply})
	target := targetFor(transport.request)
	target.BaseURL = "executor.test:3000"

	woken := Wake(context.Background(), target)

	if want := (WakeOutcome{Fault: WakeFault{ErrorType: ErrorTypeRequest}, Attempts: 1}); woken != want {
		t.Fatalf("woken = %+v, want %+v", woken, want)
	}
	if len(transport.sent) != 0 {
		t.Fatalf("sent %d requests", len(transport.sent))
	}
}

func TestWakeKeepsKnockingOnAColdExecutorWithBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := newScripted(
			errors.New("connect ECONNREFUSED"),
			errors.New("socket hang up"),
			WakeReply{Status: 502},
			WakeReply{Status: 503},
			WakeReply{Status: 200, Body: idleReply},
		)

		woken := Wake(t.Context(), targetFor(transport.request))

		if want := (WakeOutcome{Completed: true, Result: protocol.ResultIdle, Attempts: 5}); woken != want {
			t.Fatalf("woken = %+v, want %+v", woken, want)
		}
		if want := seconds(0, 1, 3, 7, 15); !reflect.DeepEqual(transport.sentAt, want) {
			t.Fatalf("sent at %v, want %v", transport.sentAt, want)
		}
	})
}

func TestWakeGivesUpOnAServiceThatNeverStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := newScripted(WakeReply{Status: 502})

		woken := Wake(t.Context(), targetFor(transport.request))

		if want := (WakeOutcome{Fault: WakeFault{Status: 502}, Attempts: 6}); woken != want {
			t.Fatalf("woken = %+v, want %+v", woken, want)
		}
		if want := seconds(0, 1, 3, 7, 15, 31); !reflect.DeepEqual(transport.sentAt, want) {
			t.Fatalf("sent at %v, want %v", transport.sentAt, want)
		}
	})
}

func TestWakeRetriesTheBusyAnswerOfAnExecutorThatPredatesDraining(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := newScripted(
			WakeReply{Status: 202, Body: `{"result":"busy"}`},
			WakeReply{Status: 200, Body: processedReply},
		)

		woken := Wake(t.Context(), targetFor(transport.request))

		if want := (WakeOutcome{Completed: true, Result: protocol.ResultProcessed, Attempts: 2}); woken != want {
			t.Fatalf("woken = %+v, want %+v", woken, want)
		}
	})
}

func TestWakeDoesNotRetryARefusal(t *testing.T) {
	cases := map[string]WakeReply{
		"an unauthorized wake":   {Status: 401},
		"any other client error": {Status: 404},
		"an Executor fault":      {Status: 500},
		"a redirect":             {Status: 307},
	}
	for _, body := range malformedReplies {
		cases["the malformed reply "+body] = WakeReply{Status: 200, Body: body}
	}
	for _, body := range []string{``, `null`, `[]`, `{"result":null}`, `{"result":1}`, `{"Result":"idle"}`, `{"result":"idle"`} {
		cases["the malformed reply "+body] = WakeReply{Status: 200, Body: body}
	}

	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			transport := newScripted(answer, WakeReply{Status: 200, Body: processedReply})

			woken := Wake(context.Background(), targetFor(transport.request))

			if want := (WakeOutcome{Fault: WakeFault{Status: answer.Status}, Attempts: 1}); woken != want {
				t.Fatalf("woken = %+v, want %+v", woken, want)
			}
			if len(transport.sentAt) != 1 {
				t.Fatalf("sent %d requests", len(transport.sentAt))
			}
		})
	}
}

func TestWakeReplyIgnoresOtherMembers(t *testing.T) {
	result, ok := parseWakeResult(`{"result":"idle","extra":[1,2]}`)
	if !ok || result != protocol.ResultIdle {
		t.Fatalf("parseWakeResult = %q, %v", result, ok)
	}
}

// untilAborted is a wake transport that never answers.
func untilAborted(ctx context.Context, _ string, _ string) (WakeReply, error) {
	<-ctx.Done()

	return WakeReply{}, ctx.Err()
}

func TestWakeDoesNotRetryAWakeThatOutlivedItsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := targetFor(untilAborted)
		target.Timeout = 11 * time.Minute
		started := time.Now()

		woken := Wake(t.Context(), target)

		if want := (WakeOutcome{Fault: WakeFault{ErrorType: ErrorTypeTimeout}, Attempts: 1}); woken != want {
			t.Fatalf("woken = %+v, want %+v", woken, want)
		}
		if elapsed := time.Since(started); elapsed != 11*time.Minute {
			t.Fatalf("the wake ended after %v", elapsed)
		}
	})
}

func TestWakeStopsRetryingWhenControlShutsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := newScripted(WakeReply{Status: 503})
		shutdown, abort := context.WithCancel(t.Context())
		time.AfterFunc(1500*time.Millisecond, abort)

		woken := Wake(shutdown, targetFor(transport.request))

		if want := (WakeOutcome{Fault: WakeFault{Status: 503}, Attempts: 2}); woken != want {
			t.Fatalf("woken = %+v, want %+v", woken, want)
		}
		if want := seconds(0, 1); !reflect.DeepEqual(transport.sentAt, want) {
			t.Fatalf("sent at %v, want %v", transport.sentAt, want)
		}
	})
}

func TestWakeInFlightIsAbortedWhenControlShutsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shutdown, abort := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, abort)

		woken := Wake(shutdown, targetFor(untilAborted))

		if want := (WakeOutcome{Fault: WakeFault{ErrorType: ErrorTypeAborted}, Attempts: 1}); woken != want {
			t.Fatalf("woken = %+v, want %+v", woken, want)
		}
	})
}

func TestExecutorWakeFailsAKindWithoutAnEndpoint(t *testing.T) {
	transport := newScripted(WakeReply{Status: 200, Body: idleReply})
	wake := NewExecutorWake(
		map[protocol.PreviewKind]Endpoint{protocol.KindVideo: {BaseURL: "http://video.test:3000", Token: testToken}},
		transport.request,
		time.Minute,
	)

	if want := (WakeOutcome{Fault: WakeFault{ErrorType: ErrorTypeNotConfigured}}); wake(context.Background(), protocol.KindPDF) != want {
		t.Fatalf("an unconfigured kind was not refused")
	}
	if want := (WakeOutcome{Completed: true, Result: protocol.ResultIdle, Attempts: 1}); wake(context.Background(), protocol.KindVideo) != want {
		t.Fatalf("the configured kind was not woken")
	}
	if want := []sentWake{{url: "http://video.test:3000/internal/v1/run-once", token: testToken}}; !reflect.DeepEqual(transport.sent, want) {
		t.Fatalf("sent = %+v, want %+v", transport.sent, want)
	}
}
