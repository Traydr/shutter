// Package dispatch is how Control runs its Executors (ADR 0032): one wake is an
// authenticated POST to an Executor's wake route, retried while the service is
// still starting, and a drain keeps waking one Executor kind until it reports
// no work.
package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"time"

	"shutter/internal/protocol"
)

// WakeReply is the status and text body of one wake response.
type WakeReply struct {
	Status int
	Body   string
}

// WakeRequest sends one authenticated wake POST. It returns an error for a
// connection failure and when ctx ends before the reply does.
type WakeRequest func(ctx context.Context, wakeURL string, token string) (WakeReply, error)

// WakeRetryDelays are the pauses between attempts of one wake. Railway answers
// the first request to a sleeping service with a refused connection or a `502`
// while it boots (about six seconds), so a wake keeps knocking for about half a
// minute.
var WakeRetryDelays = []time.Duration{
	time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
}

// MaxWakeReplyBytes is the longest wake reply Control reads.
const MaxWakeReplyBytes = 4096

// Error types a wake fault names. They classify a failure and carry none of its detail.
const (
	// ErrorTypeTimeout is a wake that outlived its own timeout.
	ErrorTypeTimeout = "TimeoutError"
	// ErrorTypeAborted is a wake cut short because Control is shutting down.
	ErrorTypeAborted = "AbortError"
	// ErrorTypeRequest is a wake that never got a reply: a refused or reset connection.
	ErrorTypeRequest = "RequestError"
	// ErrorTypeNotConfigured is a kind whose Executor Control has no endpoint for.
	ErrorTypeNotConfigured = "ExecutorNotConfigured"
	// ErrorTypePanic is a wake function that panicked.
	ErrorTypePanic = "Panic"
)

// WakeFault is what a failed wake attempt saw: an HTTP status, or the class of
// error before any arrived. Status is 0 when ErrorType is set.
type WakeFault struct {
	Status    int
	ErrorType string
}

// AttemptOutcome classifies one wake attempt.
type AttemptOutcome int

const (
	// AttemptCompleted is a `200` reply naming what the invocation did.
	AttemptCompleted AttemptOutcome = iota
	// AttemptUnavailable is worth retrying: the Executor is unreachable or still starting.
	AttemptUnavailable
	// AttemptRefused is not worth retrying.
	AttemptRefused
)

// WakeAttempt is one wake attempt. Result is set when it completed, Fault otherwise.
type WakeAttempt struct {
	Outcome AttemptOutcome
	Result  protocol.InvocationResult
	Fault   WakeFault
}

// WakeOutcome is one wake, after its retries. Result is set when Completed,
// Fault otherwise.
type WakeOutcome struct {
	Completed bool
	Result    protocol.InvocationResult
	Fault     WakeFault
	// Attempts counts the requests sent.
	Attempts int
}

// WakeTarget is one Executor to wake.
type WakeTarget struct {
	BaseURL string
	Token   string
	Request WakeRequest
	// Timeout is how long one attempt may wait for its invocation to finish.
	Timeout time.Duration
	// RetryDelays replaces WakeRetryDelays when it is not nil.
	RetryDelays []time.Duration
}

// parseWakeResult reads the result a `200` wake reply names: a JSON object
// whose `result` is `processed` or `idle`. Other members are ignored.
func parseWakeResult(body string) (protocol.InvocationResult, bool) {
	var reply map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		return "", false
	}

	var result string
	raw, present := reply["result"]
	if !present || json.Unmarshal(raw, &result) != nil {
		return "", false
	}

	switch protocol.InvocationResult(result) {
	case protocol.ResultProcessed, protocol.ResultIdle:
		return protocol.InvocationResult(result), true
	}

	return "", false
}

// wakeURL is the Executor's wake route under its base URL.
func wakeURL(baseURL string) (string, bool) {
	base, err := url.Parse(baseURL)
	if err != nil || base.Host == "" || base.Scheme != "http" && base.Scheme != "https" {
		return "", false
	}

	return base.ResolveReference(&url.URL{Path: protocol.WakeRoute}).String(), true
}

func isRetryableStatus(status int) bool {
	// `202` is a pre-drain Executor that was already busy; `502` and `503` are
	// a service that is still starting or briefly unable to claim.
	return status == 202 || status == 502 || status == 503
}

func requestErrorType(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrorTypeTimeout
	}
	if errors.Is(err, context.Canceled) {
		return ErrorTypeAborted
	}

	return ErrorTypeRequest
}

// SendWake makes one wake attempt, a POST to the Executor's wake route, and
// classifies it. ctx ending aborts the wake, as Control shuts down.
func SendWake(ctx context.Context, target WakeTarget) WakeAttempt {
	address, ok := wakeURL(target.BaseURL)
	if !ok {
		return WakeAttempt{Outcome: AttemptRefused, Fault: WakeFault{ErrorType: ErrorTypeRequest}}
	}

	attemptContext, cancel := context.WithTimeout(ctx, target.Timeout)
	defer cancel()

	reply, err := target.Request(attemptContext, address, target.Token)
	if err != nil {
		// A wake that ran out its own time held a job all along: that is not a
		// cold start, and the job is its lease's to recover.
		switch {
		case ctx.Err() != nil:
			return WakeAttempt{Outcome: AttemptRefused, Fault: WakeFault{ErrorType: ErrorTypeAborted}}
		case attemptContext.Err() != nil:
			return WakeAttempt{Outcome: AttemptRefused, Fault: WakeFault{ErrorType: ErrorTypeTimeout}}
		}

		return WakeAttempt{Outcome: AttemptUnavailable, Fault: WakeFault{ErrorType: requestErrorType(err)}}
	}

	fault := WakeFault{Status: reply.Status}
	if reply.Status == 200 {
		result, ok := parseWakeResult(reply.Body)
		if !ok {
			return WakeAttempt{Outcome: AttemptRefused, Fault: fault}
		}

		return WakeAttempt{Outcome: AttemptCompleted, Result: result}
	}
	if isRetryableStatus(reply.Status) {
		return WakeAttempt{Outcome: AttemptUnavailable, Fault: fault}
	}

	return WakeAttempt{Outcome: AttemptRefused, Fault: fault}
}

// pause waits for delay, or until ctx ends.
func pause(ctx context.Context, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// Wake is one wake, retried with backoff while the Executor is unreachable or
// still starting. A `401`, any other `4xx`, a `500`, a malformed reply, or a
// wake that outlived its timeout is not retried.
func Wake(ctx context.Context, target WakeTarget) WakeOutcome {
	delays := target.RetryDelays
	if delays == nil {
		delays = WakeRetryDelays
	}

	attempts := 0
	for {
		attempt := SendWake(ctx, target)
		attempts++

		if attempt.Outcome == AttemptCompleted {
			return WakeOutcome{Completed: true, Result: attempt.Result, Attempts: attempts}
		}
		if attempt.Outcome == AttemptRefused || attempts > len(delays) {
			return WakeOutcome{Fault: attempt.Fault, Attempts: attempts}
		}

		pause(ctx, delays[attempts-1])
		if ctx.Err() != nil {
			return WakeOutcome{Fault: attempt.Fault, Attempts: attempts}
		}
	}
}

// ExecutorWake wakes one Executor kind once, retries included. It returns
// promptly once ctx ends.
type ExecutorWake func(ctx context.Context, kind protocol.PreviewKind) WakeOutcome

// Endpoint is where one Executor kind is woken and the token it expects.
type Endpoint struct {
	BaseURL string
	Token   string
}

// NewExecutorWake wakes each kind at its endpoint. A kind without one still
// fails at dispatch time, so a submission is accepted durably and the failure
// is logged, rather than the whole Job API disappearing.
func NewExecutorWake(endpoints map[protocol.PreviewKind]Endpoint, request WakeRequest, timeout time.Duration) ExecutorWake {
	return func(ctx context.Context, kind protocol.PreviewKind) WakeOutcome {
		endpoint, configured := endpoints[kind]
		if !configured {
			return WakeOutcome{Fault: WakeFault{ErrorType: ErrorTypeNotConfigured}}
		}

		return Wake(ctx, WakeTarget{
			BaseURL: endpoint.BaseURL,
			Token:   endpoint.Token,
			Request: request,
			Timeout: timeout,
		})
	}
}
