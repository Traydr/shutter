// Package executor is the Executor process: it claims one Preview Job from
// Control, runs a Processor over it, stores the Master Preview, and reports
// back; and it serves the wake Control drives it with.
package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"shutter/executor/internal/protocol"
)

// Timing bounds. They are variables only so tests can shorten them.
var (
	// HeartbeatInterval is how often a running attempt renews its fifteen-minute processing lease.
	HeartbeatInterval = 60 * time.Second
	// AttemptDeadline ends the whole attempt, download through upload: the
	// contract's ten-minute hard timeout, inside the processing lease and inside
	// the eleven minutes Control waits on a wake.
	AttemptDeadline = 10 * time.Minute
	// ControlRequestTimeout bounds one request to Control; a slower one counts as failed.
	ControlRequestTimeout = 30 * time.Second
)

// MediaStore is the part of the Media Store an Executor depends on.
type MediaStore interface {
	// Put writes an object and returns its ETag, or "" when the store sent none.
	Put(ctx context.Context, key string, body []byte, contentType string) (string, error)
	// DeleteIfMatch deletes an object only while its ETag is still etag.
	DeleteIfMatch(ctx context.Context, key string, etag string) error
}

// Config is what an Executor needs to do work.
type Config struct {
	ControlBaseURL string
	RoleToken      string
	Store          MediaStore
	// Control sends the requests to Control.
	Control *http.Client
	// Sources sends the requests to source origins.
	Sources *http.Client
	Events  *EventLog
}

// Preview is a rendered Master Preview.
type Preview struct {
	Bytes  []byte
	Width  int
	Height int
}

// Failure is how a processing failure is reported to Control: whether to retry,
// and the code when known.
type Failure struct {
	Retryable bool
	// Code is "" when the failure has no stable code.
	Code protocol.FailureCode
}

// ProcessInput is one attempt's work order for a Processor.
type ProcessInput struct {
	Locator string
	// Directory is a private scratch directory, removed after the attempt.
	Directory            string
	Sources              *http.Client
	AllowedSourceOrigins []protocol.SourceOriginRule
}

// Processor renders the Master Preview for one kind of source.
type Processor interface {
	Kind() protocol.PreviewKind
	// Process renders the preview. ctx is aborted when Control reports the
	// attempt stale or the attempt reaches its deadline; the processor stops its
	// download and child processes and returns the cause.
	Process(ctx context.Context, input ProcessInput) (Preview, error)
	// Failure classifies whatever Process returned.
	Failure(cause error) Failure
}

var (
	// errStaleAttempt: Control answered a heartbeat with 409, so the job is no longer this attempt's.
	errStaleAttempt = errors.New("Control no longer recognizes this attempt")
	// errAttemptDeadline: the attempt reached AttemptDeadline.
	errAttemptDeadline = errors.New("attempt deadline exceeded")
)

type controlReply struct {
	status int
	body   []byte
}

func (reply controlReply) ok() bool { return reply.status >= 200 && reply.status <= 299 }

// encodeURIComponent escapes a path segment exactly as the TypeScript Executor does.
func encodeURIComponent(value string) string {
	const kept = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()"
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if strings.IndexByte(kept, c) >= 0 {
			out.WriteByte(c)
		} else {
			fmt.Fprintf(&out, "%%%02X", c)
		}
	}

	return out.String()
}

// control posts to one of Control's Executor routes with the role token. payload
// is sent as JSON, or no body when nil.
func control(config *Config, path string, payload any) (controlReply, error) {
	base, err := url.Parse(config.ControlBaseURL)
	if err != nil {
		return controlReply{}, errors.New("CONTROL_BASE_URL is not a URL")
	}

	reference, err := url.Parse(path)
	if err != nil {
		return controlReply{}, errors.New("Control route is not a URL path")
	}

	ctx, cancel := context.WithTimeout(context.Background(), ControlRequestTimeout)
	defer cancel()

	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return controlReply{}, err
		}
		body = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base.ResolveReference(reference).String(), body)
	if err != nil {
		return controlReply{}, err
	}
	request.Header.Set("Authorization", "Bearer "+config.RoleToken)
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := config.Control.Do(request)
	if err != nil {
		return controlReply{}, err
	}
	defer response.Body.Close()

	answered, err := io.ReadAll(io.LimitReader(response.Body, 1024*1024))
	if err != nil {
		return controlReply{}, err
	}

	return controlReply{status: response.StatusCode, body: answered}, nil
}

type heartbeatRequest struct {
	ProcessingToken string `json:"processingToken"`
}

type completeRequest struct {
	ProcessingToken string `json:"processingToken"`
	MasterKey       string `json:"masterKey"`
	Width           int    `json:"width"`
	Height          int    `json:"height"`
	Format          string `json:"format"`
	ObjectEtag      string `json:"objectEtag"`
}

type failRequest struct {
	ProcessingToken string               `json:"processingToken"`
	Retryable       bool                 `json:"retryable"`
	Code            protocol.FailureCode `json:"code,omitempty"`
}

// attemptEvent starts an event about a claimed attempt.
func attemptEvent(name string, claim protocol.ExecutorClaim) protocol.Event {
	return protocol.Event{
		Event:               name,
		SourceHash:          protocol.SourceFingerprint(claim.SpaceID, claim.SourceID),
		ProcessingTokenHash: protocol.ProcessingTokenFingerprint(claim.ProcessingToken),
		Kind:                string(claim.Kind),
		ExecutionCycle:      &claim.ExecutionCycle,
		AttemptNumber:       &claim.AttemptNumber,
	}
}

// sendHeartbeat renews the attempt's lease. A 409 means the job is no longer
// this attempt's, so the attempt is aborted; any other failure is logged and
// left to the next beat, since the lease outlasts many missed ones.
func sendHeartbeat(config *Config, path string, claim protocol.ExecutorClaim, abort context.CancelCauseFunc) {
	event := attemptEvent("executor.heartbeat_failed", claim)
	event.Outcome = "failed"
	event.FailureCode = "service_unavailable"

	reply, err := control(config, path, heartbeatRequest{ProcessingToken: claim.ProcessingToken})
	switch {
	case err != nil:
		event.ErrorType = errorType(err)
	case reply.ok():
		return
	case reply.status == http.StatusConflict:
		abort(errStaleAttempt)

		return
	default:
		event.HTTPStatusCode = reply.status
	}

	config.Events.Error(event)
}

// errorType names a failed request for the log without any of its detail.
func errorType(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "TimeoutError"
	}

	return "RequestError"
}

type processed struct {
	preview Preview
	err     error
}

// processUntilAborted runs the processor and returns as soon as it finishes or
// ctx is aborted, so the deadline holds even for work that does not stop when asked.
func processUntilAborted(ctx context.Context, processor Processor, input ProcessInput) (Preview, error) {
	done := make(chan processed, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- processed{err: errors.New("processor panicked")}
			}
		}()

		preview, err := processor.Process(ctx, input)
		done <- processed{preview: preview, err: err}
	}()

	select {
	case result := <-done:
		return result.preview, result.err
	case <-ctx.Done():
		return Preview{}, context.Cause(ctx)
	}
}

// RunOnce is one Executor Invocation: it claims at most one job and settles it.
func RunOnce(config *Config, processor Processor) (protocol.InvocationResult, error) {
	kind := processor.Kind()
	claimed, err := control(config, fmt.Sprintf("/internal/v1/executors/%s/claim", kind), nil)
	if err != nil {
		return "", err
	}
	if claimed.status == http.StatusNoContent {
		return protocol.ResultIdle, nil
	}

	// Control settled a job for good while serving the claim (its resolver is
	// gone, its capability expired): that job is done with, and there may be more.
	if claimed.status == http.StatusConflict {
		return protocol.ResultProcessed, nil
	}
	if !claimed.ok() {
		return "", fmt.Errorf("Control claim failed with %d", claimed.status)
	}

	claim, err := protocol.ParseExecutorClaim(claimed.body)
	if err != nil {
		return "", err
	}
	if claim.Kind != kind {
		return "", errors.New("Control returned the wrong preview kind")
	}

	startedAt := time.Now()
	accepted := attemptEvent("executor.claimed", claim)
	accepted.Outcome = "accepted"
	config.Events.Info(accepted)

	directory, err := os.MkdirTemp("", fmt.Sprintf("shutter-%s-", kind))
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(directory)

	transition := fmt.Sprintf(
		"/internal/v1/executors/%s/jobs/%s/%s",
		kind, encodeURIComponent(claim.SpaceID), encodeURIComponent(claim.SourceID),
	)
	attempt, abort := context.WithCancelCause(context.Background())
	defer abort(context.Canceled)
	deadline := time.AfterFunc(AttemptDeadline, func() { abort(errAttemptDeadline) })
	defer deadline.Stop()

	heartbeats := time.NewTicker(HeartbeatInterval)
	defer heartbeats.Stop()
	go func() {
		for {
			select {
			case <-attempt.Done():
				return
			case <-heartbeats.C:
				// A heartbeat never takes the process down: Control being briefly
				// unreachable must not crash an Executor mid-job.
				go func() {
					defer func() { _ = recover() }()
					sendHeartbeat(config, transition+"/heartbeat", claim, abort)
				}()
			}
		}
	}()

	emit := func(name string, failureCode string) {
		event := attemptEvent(name, claim)
		duration := time.Since(startedAt).Milliseconds()
		event.DurationMs = &duration
		event.Outcome = "failed"
		if name == "executor.completed" {
			event.Outcome = "ready"
		}
		event.FailureCode = failureCode
		if name == "executor.completed" {
			config.Events.Info(event)
		} else {
			config.Events.Error(event)
		}
	}

	uploaded := false
	objectEtag := ""
	work := func() error {
		// Raced against the abort too, so the deadline holds even for work that
		// does not stop when asked.
		preview, err := processUntilAborted(attempt, processor, ProcessInput{
			Locator:              claim.Locator,
			Directory:            directory,
			Sources:              config.Sources,
			AllowedSourceOrigins: claim.AllowedSourceOrigins,
		})
		if err != nil {
			return err
		}

		objectEtag, err = config.Store.Put(attempt, claim.OutputKey, preview.Bytes, "image/webp")
		if err != nil {
			return err
		}
		uploaded = true

		completed, err := control(config, transition+"/complete", completeRequest{
			ProcessingToken: claim.ProcessingToken,
			MasterKey:       claim.OutputKey,
			Width:           preview.Width,
			Height:          preview.Height,
			Format:          "webp",
			ObjectEtag:      objectEtag,
		})
		if err != nil {
			return err
		}
		if completed.ok() {
			emit("executor.completed", "")

			return nil
		}
		if completed.status == http.StatusConflict {
			deleteUploadedAttempt(config, claim.OutputKey, objectEtag)
			uploaded = false
			emit("executor.stale_completion", "stale_attempt")

			return nil
		}

		return fmt.Errorf("Control completion failed with %d", completed.status)
	}

	err = work()
	if err == nil {
		return protocol.ResultProcessed, nil
	}

	// Control has already moved the job on: a fail report would be refused, and
	// an upload stays put as after any ambiguous completion.
	cause := context.Cause(attempt)
	if errors.Is(cause, errStaleAttempt) {
		emit("executor.failed", "stale_attempt")

		return protocol.ResultProcessed, nil
	}

	failure := Failure{Retryable: true}
	if !errors.Is(cause, errAttemptDeadline) {
		failure = processor.Failure(err)
	}
	emit("executor.failed", string(failure.Code))

	failed, err := control(config, transition+"/fail", failRequest{
		ProcessingToken: claim.ProcessingToken,
		Retryable:       failure.Retryable,
		Code:            failure.Code,
	})
	if err != nil {
		// Prefer an orphaned object over deleting a master Control may already own.
		return protocol.ResultProcessed, nil
	}
	if uploaded && failed.status == http.StatusNoContent {
		deleteUploadedAttempt(config, claim.OutputKey, objectEtag)
	}

	return protocol.ResultProcessed, nil
}

func deleteUploadedAttempt(config *Config, key string, objectEtag string) {
	if objectEtag == "" {
		return
	}

	// A precondition failure means a newer object owns the key; leave it alone.
	_ = config.Store.DeleteIfMatch(context.Background(), key, objectEtag)
}

// Classify reports a ProcessingFailure with its own verdict and code, and
// anything else as retryable without one.
func Classify(cause error) Failure {
	var failure *protocol.ProcessingFailure
	if errors.As(cause, &failure) {
		return Failure{Retryable: failure.Retryable, Code: failure.Code}
	}

	return Failure{Retryable: true}
}
