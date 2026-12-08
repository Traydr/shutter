package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"shutter/executor/internal/protocol"
)

const roleToken = "role-token-that-is-at-least-32-chars"

const claimBody = `{
	"spaceId": "example private",
	"sourceId": "sha256:source/1",
	"kind": "video",
	"locator": "https://example.test/source.mp4",
	"outputKey": "masters/source-1.webp",
	"processingToken": "processing-token",
	"executionCycle": 0,
	"attemptNumber": 1,
	"allowedSourceOrigins": [{"origin": "https://example.test"}]
}`

const transition = "/internal/v1/executors/video/jobs/example%20private/sha256%3Asource%2F1"

type call struct {
	path string
	auth string
	body string
}

// fakeControl is Control's Executor routes, answering each with a configurable status.
type fakeControl struct {
	*httptest.Server
	mu        sync.Mutex
	calls     []call
	claim     func(http.ResponseWriter)
	statuses  map[string]int
	unreached map[string]bool
}

func newControl(t *testing.T) *fakeControl {
	t.Helper()
	control := &fakeControl{
		claim:     func(response http.ResponseWriter) { _, _ = io.WriteString(response, claimBody) },
		statuses:  map[string]int{},
		unreached: map[string]bool{},
	}
	control.Server = httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		step := request.URL.EscapedPath()[strings.LastIndex(request.URL.EscapedPath(), "/")+1:]
		control.mu.Lock()
		control.calls = append(control.calls, call{request.URL.EscapedPath(), request.Header.Get("Authorization"), string(body)})
		status, configured := control.statuses[step]
		unreached := control.unreached[step]
		control.mu.Unlock()

		switch {
		case unreached:
			panic(http.ErrAbortHandler)
		case step == "claim":
			control.claim(response)
		case configured:
			response.WriteHeader(status)
		default:
			response.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(control.Close)

	return control
}

func (control *fakeControl) paths() []string {
	control.mu.Lock()
	defer control.mu.Unlock()
	var paths []string
	for _, made := range control.calls {
		paths = append(paths, made.path)
	}

	return paths
}

func (control *fakeControl) body(step string) string {
	control.mu.Lock()
	defer control.mu.Unlock()
	for _, made := range control.calls {
		if strings.HasSuffix(made.path, "/"+step) {
			return made.body
		}
	}

	return ""
}

type fakeStore struct {
	mu      sync.Mutex
	puts    []string
	deletes []string
	putErr  error
}

func (store *fakeStore) Put(_ context.Context, key string, body []byte, contentType string) (string, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.putErr != nil {
		return "", store.putErr
	}
	store.puts = append(store.puts, fmt.Sprintf("%s %s %d", key, contentType, len(body)))

	return `"etag-1"`, nil
}

func (store *fakeStore) DeleteIfMatch(_ context.Context, key string, etag string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.deletes = append(store.deletes, key+" "+etag)

	return nil
}

type fakeProcessor struct {
	process func(ctx context.Context, input ProcessInput) (Preview, error)
}

func (fakeProcessor) Kind() protocol.PreviewKind { return protocol.KindVideo }

func (processor fakeProcessor) Process(ctx context.Context, input ProcessInput) (Preview, error) {
	if processor.process != nil {
		return processor.process(ctx, input)
	}

	return Preview{Bytes: []byte{1}, Width: 1920, Height: 1080}, nil
}

func (fakeProcessor) Failure(cause error) Failure { return Classify(cause) }

type harness struct {
	control *fakeControl
	store   *fakeStore
	config  *Config
	logs    *bytes.Buffer
}

func setup(t *testing.T) harness {
	t.Helper()
	control := newControl(t)
	store := &fakeStore{}
	logs := &lockedBuffer{}

	return harness{
		control: control,
		store:   store,
		logs:    &logs.buffer,
		config: &Config{
			ControlBaseURL: control.URL,
			RoleToken:      roleToken,
			Store:          store,
			Control:        control.Client(),
			Sources:        http.DefaultClient,
			Events:         NewEventLog(logs, logs),
		},
	}
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (locked *lockedBuffer) Write(chunk []byte) (int, error) {
	locked.mu.Lock()
	defer locked.mu.Unlock()

	return locked.buffer.Write(chunk)
}

// events decodes the logged lines and fails on anything that is not a known event field.
func (h harness) events(t *testing.T) []protocol.Event {
	t.Helper()
	var events []protocol.Event
	for _, line := range strings.Split(strings.TrimSpace(h.logs.String()), "\n") {
		if line == "" {
			continue
		}
		for _, secret := range []string{"example private", "sha256:source", "processing-token", "example.test", "source-1"} {
			if strings.Contains(line, secret) {
				t.Fatalf("log line carries %q: %s", secret, line)
			}
		}

		decoder := json.NewDecoder(strings.NewReader(line))
		decoder.DisallowUnknownFields()
		var event protocol.Event
		if err := decoder.Decode(&event); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		events = append(events, event)
	}

	return events
}

func names(events []protocol.Event) string {
	var out []string
	for _, event := range events {
		out = append(out, event.Level+":"+event.Event+":"+event.FailureCode)
	}

	return strings.Join(out, " ")
}

func shorten[T any](t *testing.T, target *T, value T) {
	t.Helper()
	previous := *target
	*target = value
	t.Cleanup(func() { *target = previous })
}

func TestRunOnceClaimsProcessesUploadsAndCompletes(t *testing.T) {
	h := setup(t)
	var input ProcessInput
	result, err := RunOnce(h.config, fakeProcessor{process: func(_ context.Context, given ProcessInput) (Preview, error) {
		input = given

		return Preview{Bytes: []byte{1, 2, 3}, Width: 1920, Height: 1080}, nil
	}})
	if err != nil || result != protocol.ResultProcessed {
		t.Fatalf("got %q, %v", result, err)
	}

	want := []string{"/internal/v1/executors/video/claim", transition + "/complete"}
	if got := h.control.paths(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("requests %v, want %v", got, want)
	}
	if auth := h.control.calls[0].auth; auth != "Bearer "+roleToken {
		t.Fatalf("Authorization %q", auth)
	}
	if got := h.control.body("complete"); got != `{"processingToken":"processing-token","masterKey":"masters/source-1.webp","width":1920,"height":1080,"format":"webp","objectEtag":"\"etag-1\""}` {
		t.Fatalf("complete body %s", got)
	}
	if fmt.Sprint(h.store.puts) != "[masters/source-1.webp image/webp 3]" || len(h.store.deletes) != 0 {
		t.Fatalf("store puts %v, deletes %v", h.store.puts, h.store.deletes)
	}
	if input.Locator != "https://example.test/source.mp4" || len(input.AllowedSourceOrigins) != 1 {
		t.Fatalf("processor input %+v", input)
	}
	if _, err := http.Dir(input.Directory).Open("."); err == nil {
		t.Fatal("the scratch directory outlived the attempt")
	}

	events := h.events(t)
	if names(events) != "info:executor.claimed: info:executor.completed:" {
		t.Fatalf("events %s", names(events))
	}
	if events[1].SourceHash != protocol.SourceFingerprint("example private", "sha256:source/1") || events[1].Outcome != "ready" || *events[1].AttemptNumber != 1 {
		t.Fatalf("completed event %+v", events[1])
	}
}

func TestRunOnceAnswersIdleWhenThereIsNothingToClaim(t *testing.T) {
	h := setup(t)
	h.control.claim = func(response http.ResponseWriter) { response.WriteHeader(http.StatusNoContent) }
	result, err := RunOnce(h.config, fakeProcessor{})
	if err != nil || result != protocol.ResultIdle || len(h.control.paths()) != 1 {
		t.Fatalf("got %q, %v after %v", result, err, h.control.paths())
	}
}

func TestRunOnceCountsAJobControlSettledWhileClaimingAsProcessed(t *testing.T) {
	for _, code := range []string{"configuration_error", "internal_invariant", "source_expired"} {
		h := setup(t)
		h.control.claim = func(response http.ResponseWriter) {
			response.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(response, `{"error":{"code":"`+code+`"}}`)
		}
		result, err := RunOnce(h.config, fakeProcessor{})
		if err != nil || result != protocol.ResultProcessed || len(h.control.paths()) != 1 {
			t.Fatalf("%s: got %q, %v", code, result, err)
		}
	}
}

func TestRunOnceFailsTheInvocationWhenControlCannotServeTheClaim(t *testing.T) {
	for name, claim := range map[string]func(http.ResponseWriter){
		"a server error":    func(response http.ResponseWriter) { response.WriteHeader(http.StatusInternalServerError) },
		"a malformed claim": func(response http.ResponseWriter) { _, _ = io.WriteString(response, `{"spaceId":"x"}`) },
		"another kind's work": func(response http.ResponseWriter) {
			_, _ = io.WriteString(response, strings.Replace(claimBody, `"video"`, `"pdf"`, 1))
		},
	} {
		h := setup(t)
		h.control.claim = claim
		if _, err := RunOnce(h.config, fakeProcessor{}); err == nil {
			t.Errorf("%s: the invocation succeeded", name)
		}
	}
}

func TestRunOnceConditionallyDeletesItsMasterPreviewAfterALostComplete(t *testing.T) {
	h := setup(t)
	h.control.statuses["complete"] = http.StatusConflict
	result, err := RunOnce(h.config, fakeProcessor{})
	if err != nil || result != protocol.ResultProcessed {
		t.Fatalf("got %q, %v", result, err)
	}
	if fmt.Sprint(h.store.deletes) != `[masters/source-1.webp "etag-1"]` {
		t.Fatalf("deletes %v", h.store.deletes)
	}
	if strings.Contains(strings.Join(h.control.paths(), " "), "/fail") {
		t.Fatal("a stale completion was also reported as a failure")
	}
	if got := names(h.events(t)); got != "info:executor.claimed: error:executor.stale_completion:stale_attempt" {
		t.Fatalf("events %s", got)
	}
}

func TestRunOnceReportsAFailedCompletionAndDeletesOnlyWhenControlAcceptsTheReport(t *testing.T) {
	for failStatus, deletes := range map[int]int{http.StatusNoContent: 1, http.StatusConflict: 0} {
		h := setup(t)
		h.control.statuses["complete"] = http.StatusInternalServerError
		h.control.statuses["fail"] = failStatus
		result, err := RunOnce(h.config, fakeProcessor{})
		if err != nil || result != protocol.ResultProcessed {
			t.Fatalf("got %q, %v", result, err)
		}
		if got := h.control.body("fail"); got != `{"processingToken":"processing-token","retryable":true}` {
			t.Fatalf("fail body %s", got)
		}
		if len(h.store.deletes) != deletes {
			t.Fatalf("fail answered %d: %d deletes, want %d", failStatus, len(h.store.deletes), deletes)
		}
	}
}

func TestRunOnceKeepsTheUploadWhenTheFailReportCannotReachControl(t *testing.T) {
	h := setup(t)
	h.control.statuses["complete"] = http.StatusInternalServerError
	h.control.unreached["fail"] = true
	result, err := RunOnce(h.config, fakeProcessor{})
	if err != nil || result != protocol.ResultProcessed || len(h.store.deletes) != 0 {
		t.Fatalf("got %q, %v, deletes %v", result, err, h.store.deletes)
	}
}

func TestRunOnceReportsAProcessingFailureWithoutUploading(t *testing.T) {
	h := setup(t)
	result, err := RunOnce(h.config, fakeProcessor{process: func(context.Context, ProcessInput) (Preview, error) {
		return Preview{}, protocol.Terminal(protocol.FailureSourceCorrupt, "video has no decodable frame")
	}})
	if err != nil || result != protocol.ResultProcessed {
		t.Fatalf("got %q, %v", result, err)
	}
	if got := h.control.body("fail"); got != `{"processingToken":"processing-token","retryable":false,"code":"source_corrupt"}` {
		t.Fatalf("fail body %s", got)
	}
	if len(h.store.puts) != 0 {
		t.Fatalf("uploaded %v", h.store.puts)
	}
	if got := names(h.events(t)); got != "info:executor.claimed: error:executor.failed:source_corrupt" {
		t.Fatalf("events %s", got)
	}
}

func TestRunOnceReportsAFailedUploadAsRetryable(t *testing.T) {
	h := setup(t)
	h.store.putErr = errors.New("store down")
	if result, err := RunOnce(h.config, fakeProcessor{}); err != nil || result != protocol.ResultProcessed {
		t.Fatalf("got %q, %v", result, err)
	}
	if got := h.control.body("fail"); got != `{"processingToken":"processing-token","retryable":true}` || len(h.store.deletes) != 0 {
		t.Fatalf("fail body %s, deletes %v", got, h.store.deletes)
	}
}

func TestRunOnceLogsAHeartbeatControlCouldNotAnswerAndKeepsWorking(t *testing.T) {
	shorten(t, &HeartbeatInterval, 20*time.Millisecond)
	h := setup(t)
	h.control.statuses["heartbeat"] = http.StatusBadGateway
	result, err := RunOnce(h.config, fakeProcessor{process: func(context.Context, ProcessInput) (Preview, error) {
		time.Sleep(150 * time.Millisecond)

		return Preview{Bytes: []byte{1}, Width: 10, Height: 10}, nil
	}})
	if err != nil || result != protocol.ResultProcessed {
		t.Fatalf("got %q, %v", result, err)
	}
	if got := h.control.body("heartbeat"); got != `{"processingToken":"processing-token"}` {
		t.Fatalf("heartbeat body %s", got)
	}

	var failed, completed bool
	for _, event := range h.events(t) {
		failed = failed || event.Event == "executor.heartbeat_failed" && event.HTTPStatusCode == http.StatusBadGateway && event.FailureCode == "service_unavailable"
		completed = completed || event.Event == "executor.completed"
	}
	if !failed || !completed {
		t.Fatalf("events %s", names(h.events(t)))
	}
}

func TestRunOnceAbortsTheAttemptWhenAHeartbeatFindsItStale(t *testing.T) {
	shorten(t, &HeartbeatInterval, 20*time.Millisecond)
	h := setup(t)
	h.control.statuses["heartbeat"] = http.StatusConflict
	// The attempt is abandoned rather than awaited, so the reason crosses back on a channel.
	causes := make(chan error, 1)
	result, err := RunOnce(h.config, fakeProcessor{process: func(ctx context.Context, _ ProcessInput) (Preview, error) {
		<-ctx.Done()
		causes <- context.Cause(ctx)

		return Preview{}, context.Cause(ctx)
	}})
	if cause := <-causes; err != nil || result != protocol.ResultProcessed || !errors.Is(cause, errStaleAttempt) {
		t.Fatalf("got %q, %v, cause %v", result, err, cause)
	}
	if joined := strings.Join(h.control.paths(), " "); strings.Contains(joined, "/fail") || strings.Contains(joined, "/complete") {
		t.Fatalf("a stale attempt reported back: %s", joined)
	}
	if got := names(h.events(t)); got != "info:executor.claimed: error:executor.failed:stale_attempt" {
		t.Fatalf("events %s", got)
	}
}

func TestRunOnceEndsTheWholeAttemptAtItsDeadlineEvenForWorkThatIgnoresTheSignal(t *testing.T) {
	shorten(t, &AttemptDeadline, 50*time.Millisecond)
	h := setup(t)
	release := make(chan struct{})
	defer close(release)
	started := time.Now()
	result, err := RunOnce(h.config, fakeProcessor{process: func(context.Context, ProcessInput) (Preview, error) {
		<-release

		return Preview{}, protocol.Terminal(protocol.FailureSourceCorrupt, "never reported")
	}})
	if err != nil || result != protocol.ResultProcessed || time.Since(started) > 5*time.Second {
		t.Fatalf("got %q, %v after %s", result, err, time.Since(started))
	}
	if got := h.control.body("fail"); got != `{"processingToken":"processing-token","retryable":true}` {
		t.Fatalf("fail body %s", got)
	}
}

func wake(t *testing.T, executor *Executor, authorization string) (int, string) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, protocol.WakeRoute, nil)
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	response := httptest.NewRecorder()
	executor.ServeHTTP(response, request)

	return response.Code, response.Body.String()
}

func configured() *Config {
	sink := &lockedBuffer{}

	return &Config{RoleToken: roleToken, Events: NewEventLog(sink, sink)}
}

func TestWakeIsAuthenticatedWithTheExecutorRoleToken(t *testing.T) {
	runs := 0
	executor := New(protocol.KindVideo, configured(), func(*Config) (protocol.InvocationResult, error) {
		runs++

		return protocol.ResultIdle, nil
	})

	for name, header := range map[string]string{
		"no credential":    "",
		"another token":    "Bearer another-token-that-is-at-least-32-chars",
		"another scheme":   "Basic " + roleToken,
		"a token's prefix": "Bearer " + roleToken[:len(roleToken)-1],
	} {
		if status, body := wake(t, executor, header); status != http.StatusUnauthorized || body != `{"error":{"code":"unauthorized"}}` {
			t.Errorf("%s: %d %s", name, status, body)
		}
	}
	if runs != 0 {
		t.Fatalf("an unauthenticated wake ran %d invocations", runs)
	}

	if status, body := wake(t, executor, "Bearer "+roleToken); status != http.StatusOK || body != `{"result":"idle"}` {
		t.Fatalf("authenticated: %d %s", status, body)
	}

	short := New(protocol.KindVideo, &Config{RoleToken: "short"}, func(*Config) (protocol.InvocationResult, error) {
		return protocol.ResultIdle, nil
	})
	if status, _ := wake(t, short, "Bearer short"); status != http.StatusUnauthorized {
		t.Fatalf("a short role token was accepted: %d", status)
	}
	if status, _ := wake(t, New(protocol.KindVideo, nil, nil), "Bearer "+roleToken); status != http.StatusUnauthorized {
		t.Fatalf("an unconfigured Executor accepted a wake: %d", status)
	}
}

func TestWakeAnswersEachInvocationResultWithItsPinnedReply(t *testing.T) {
	for result, reply := range map[protocol.InvocationResult]string{
		protocol.ResultProcessed: `{"result":"processed"}`,
		protocol.ResultIdle:      `{"result":"idle"}`,
	} {
		executor := New(protocol.KindVideo, configured(), func(*Config) (protocol.InvocationResult, error) { return result, nil })
		if status, body := wake(t, executor, "Bearer "+roleToken); status != http.StatusOK || body != reply {
			t.Errorf("%s: %d %s", result, status, body)
		}
	}
}

// gated is a Runner whose invocations each block until released with a result.
type gated struct {
	started chan struct{}
	release chan protocol.InvocationResult
	mu      sync.Mutex
	running int
	peak    int
	runs    int
}

func newGated() *gated {
	return &gated{started: make(chan struct{}, 8), release: make(chan protocol.InvocationResult)}
}

func (g *gated) run(*Config) (protocol.InvocationResult, error) {
	g.mu.Lock()
	g.running++
	g.runs++
	g.peak = max(g.peak, g.running)
	g.mu.Unlock()
	g.started <- struct{}{}
	result := <-g.release
	g.mu.Lock()
	g.running--
	g.mu.Unlock()
	if result == "" {
		return "", errors.New("Control unreachable")
	}

	return result, nil
}

func wakeAsync(t *testing.T, executor *Executor) chan string {
	t.Helper()
	answered := make(chan string, 1)
	go func() {
		status, body := wake(t, executor, "Bearer "+roleToken)
		answered <- fmt.Sprintf("%d %s", status, body)
	}()

	return answered
}

func TestWakeDuringAnInvocationThatProcessedAJobAnswersWithThatResult(t *testing.T) {
	runner := newGated()
	executor := New(protocol.KindVideo, configured(), runner.run)
	first := wakeAsync(t, executor)
	<-runner.started
	second := wakeAsync(t, executor)
	time.Sleep(50 * time.Millisecond)
	runner.release <- protocol.ResultProcessed

	for _, answered := range []chan string{first, second} {
		if got := <-answered; got != `200 {"result":"processed"}` {
			t.Fatalf("got %s", got)
		}
	}
	if runner.runs != 1 {
		t.Fatalf("%d invocations, want 1", runner.runs)
	}
}

func TestWakeRunsItsOwnInvocationAfterOneInFlightFoundNothingOneAtATime(t *testing.T) {
	runner := newGated()
	executor := New(protocol.KindVideo, configured(), runner.run)
	first := wakeAsync(t, executor)
	<-runner.started
	second := wakeAsync(t, executor)
	time.Sleep(50 * time.Millisecond)
	runner.release <- protocol.ResultIdle
	<-runner.started
	runner.release <- protocol.ResultProcessed

	if got := <-first; got != `200 {"result":"idle"}` {
		t.Fatalf("first got %s", got)
	}
	if got := <-second; got != `200 {"result":"processed"}` {
		t.Fatalf("second got %s", got)
	}
	if runner.runs != 2 || runner.peak != 1 {
		t.Fatalf("%d invocations, %d at once", runner.runs, runner.peak)
	}
}

func TestWakeAnswers503WhenItsInvocationFailsAndTheNextRunsAFreshOne(t *testing.T) {
	runner := newGated()
	executor := New(protocol.KindVideo, configured(), runner.run)
	first := wakeAsync(t, executor)
	<-runner.started
	runner.release <- ""
	if got := <-first; got != `503 {"error":{"code":"service_unavailable"}}` {
		t.Fatalf("got %s", got)
	}

	second := wakeAsync(t, executor)
	<-runner.started
	runner.release <- protocol.ResultIdle
	if got := <-second; got != `200 {"result":"idle"}` {
		t.Fatalf("got %s", got)
	}
}

func TestBootClaimsOnceAndAWakeThatArrivesMeanwhileJoinsThatInvocation(t *testing.T) {
	runner := newGated()
	executor := New(protocol.KindVideo, configured(), runner.run)
	booted := make(chan struct{})
	go func() {
		executor.Boot()
		close(booted)
	}()
	<-runner.started
	joined := wakeAsync(t, executor)
	time.Sleep(50 * time.Millisecond)
	runner.release <- protocol.ResultProcessed
	<-booted
	if got := <-joined; got != `200 {"result":"processed"}` || runner.runs != 1 {
		t.Fatalf("got %s after %d invocations", got, runner.runs)
	}
}

func TestBootSurvivesAFailedInvocationAndDoesNothingWithoutConfiguration(t *testing.T) {
	failing := New(protocol.KindVideo, configured(), func(*Config) (protocol.InvocationResult, error) {
		return "", errors.New("Control unreachable")
	})
	failing.Boot()
	if status, _ := wake(t, failing, "Bearer "+roleToken); status != http.StatusServiceUnavailable {
		t.Fatalf("after a failed boot the wake answered %d", status)
	}

	runs := 0
	unconfigured := New(protocol.KindVideo, nil, func(*Config) (protocol.InvocationResult, error) {
		runs++

		return protocol.ResultIdle, nil
	})
	unconfigured.Boot()
	if runs != 0 {
		t.Fatal("an unconfigured Executor claimed on boot")
	}
}

func TestHealthCheckAndUnknownRoutes(t *testing.T) {
	executor := New(protocol.KindPDF, nil, nil)
	for route, want := range map[string]int{"/healthz": http.StatusOK, "/": http.StatusNotFound, protocol.WakeRoute: http.StatusNotFound} {
		response := httptest.NewRecorder()
		executor.ServeHTTP(response, httptest.NewRequest(http.MethodGet, route, nil))
		if response.Code != want {
			t.Errorf("GET %s answered %d, want %d", route, response.Code, want)
		}
		if route == "/healthz" && response.Body.String() != `{"ok":true,"service":"executor-pdf"}` {
			t.Errorf("health body %s", response.Body.String())
		}
	}
}

func TestSettledRunsOnceTheExecutorHasBeenQuietAfterWork(t *testing.T) {
	shorten(t, &SettleDelay, 60*time.Millisecond)
	results := make(chan protocol.InvocationResult, 8)
	executor := New(protocol.KindVideo, configured(), func(*Config) (protocol.InvocationResult, error) {
		return <-results, nil
	})
	settled := make(chan struct{}, 8)
	executor.Settled = func() { settled <- struct{}{} }

	// A drain: wakes arrive back to back, so nothing is released between its jobs.
	for range 3 {
		results <- protocol.ResultProcessed
		wake(t, executor, "Bearer "+roleToken)
		time.Sleep(20 * time.Millisecond)
	}
	results <- protocol.ResultIdle
	wake(t, executor, "Bearer "+roleToken)

	select {
	case <-settled:
	case <-time.After(2 * time.Second):
		t.Fatal("memory was never released after the drain")
	}

	// A later wake that finds nothing has loaded no tools, so there is nothing to release.
	results <- protocol.ResultIdle
	wake(t, executor, "Bearer "+roleToken)
	select {
	case <-settled:
		t.Fatal("released again after an idle wake, or twice for one drain")
	case <-time.After(200 * time.Millisecond):
	}
}
