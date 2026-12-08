package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shutter/internal/protocol"
)

const openObserveHeaders = "Authorization=Basic%20dXNlcjpwYXNzd29yZA%3D%3D,stream-name=default"

// stdoutBuffer is a stdout the tests can read while the logger writes.
type stdoutBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (out *stdoutBuffer) Write(data []byte) (int, error) {
	out.mu.Lock()
	defer out.mu.Unlock()

	return out.buffer.Write(data)
}

func (out *stdoutBuffer) String() string {
	out.mu.Lock()
	defer out.mu.Unlock()

	return out.buffer.String()
}

func (out *stdoutBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()

	lines := []map[string]any{}
	for _, raw := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if raw == "" {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("stdout line is not JSON: %q", raw)
		}
		lines = append(lines, line)
	}

	return lines
}

// export is one request the collector received.
type export struct {
	header http.Header
	path   string
	// body is the request body after gunzip.
	body []byte
}

// collector is an OTLP endpoint that records what it is sent.
type collector struct {
	server *httptest.Server
	mu     sync.Mutex
	got    []export
	// answer decides the status of the nth request, counted from 1; nil answers 200.
	answer func(call int) int
	// hold, when not nil, keeps every request open until it is closed.
	hold chan struct{}
}

func newCollector(t *testing.T) *collector {
	t.Helper()

	collecting := &collector{}
	collecting.server = httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		received := export{header: request.Header.Clone(), path: request.URL.Path}
		if request.Header.Get("Content-Encoding") == "gzip" {
			if reader, err := gzip.NewReader(request.Body); err == nil {
				received.body, _ = io.ReadAll(reader)
			}
		}

		collecting.mu.Lock()
		collecting.got = append(collecting.got, received)
		call := len(collecting.got)
		answer, hold := collecting.answer, collecting.hold
		collecting.mu.Unlock()

		if hold != nil {
			select {
			case <-hold:
			case <-request.Context().Done():
				return
			}
		}
		status := http.StatusOK
		if answer != nil {
			status = answer(call)
		}
		response.Header().Set("Content-Type", "application/json")
		response.WriteHeader(status)
		_, _ = response.Write([]byte("{}"))
	}))
	t.Cleanup(collecting.server.Close)

	return collecting
}

func (collecting *collector) endpoint() string { return collecting.server.URL + "/api/default/v1/logs" }

func (collecting *collector) exports() []export {
	collecting.mu.Lock()
	defer collecting.mu.Unlock()

	return append([]export(nil), collecting.got...)
}

func (collecting *collector) environment() Environment {
	return Environment{OTLPEndpoint: collecting.endpoint(), OTLPHeaders: openObserveHeaders}
}

// records counts the log records in every export received so far.
func (collecting *collector) records(t *testing.T) []map[string]any {
	t.Helper()

	records := []map[string]any{}
	for _, received := range collecting.exports() {
		var decoded struct {
			ResourceLogs []struct {
				ScopeLogs []struct {
					LogRecords []map[string]any `json:"logRecords"`
				} `json:"scopeLogs"`
			} `json:"resourceLogs"`
		}
		if err := json.Unmarshal(received.body, &decoded); err != nil {
			t.Fatalf("export is not OTLP JSON: %v", err)
		}
		for _, resource := range decoded.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				records = append(records, scope.LogRecords...)
			}
		}
	}

	return records
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func shutdown(t *testing.T, log *Log) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := log.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func count(value int64) *int64 { return &value }

func TestLoggerDropsMalformedFieldsAndNeverSendsCredentialsToAnUnapprovedEndpoint(t *testing.T) {
	collecting := newCollector(t)
	stdout := &stdoutBuffer{}
	// The endpoint is configured but nothing approves it.
	log := New(collecting.environment(), Options{Stdout: stdout})

	log.Emit(Info, protocol.Event{
		Event:   "control.job.completed",
		Kind:    "video",
		Outcome: "ready",
		// Values that are not well-formed for their field, such as text that
		// reached the event by mistake, must be dropped.
		ErrorType:  "https://secret.example/source?token=value",
		RequestID:  "Bearer secret",
		HTTPRoute:  "/v1/spaces/secret-space/sources/secret.example",
		HTTPMethod: "get secret.example",
		Features:   "secret.example",
		SourceHash: "secret.example",
	})
	shutdown(t, log)

	output := stdout.String()
	if len(collecting.exports()) != 0 {
		t.Fatalf("an unapproved endpoint received %d requests", len(collecting.exports()))
	}
	for _, forbidden := range []string{"secret.example", "secret-space", "Bearer secret", "dXNlcjpwYXNzd29yZA"} {
		if strings.Contains(output, forbidden) {
			t.Errorf("stdout contains %q", forbidden)
		}
	}

	lines := stdout.lines(t)
	if len(lines) != 2 {
		t.Fatalf("stdout has %d lines: %s", len(lines), output)
	}
	if lines[0]["event"] != "control.telemetry.configuration_failed" || lines[0]["level"] != "error" ||
		lines[0]["errorType"] != "ConfigurationError" || lines[0]["failureCode"] != "service_unavailable" {
		t.Errorf("configuration failure line = %v", lines[0])
	}
	if lines[1]["event"] != "control.job.completed" || lines[1]["kind"] != "video" || lines[1]["outcome"] != "ready" || len(lines[1]) != 6 {
		t.Errorf("event line = %v", lines[1])
	}
}

func TestLoggerReplacesAnUnknownEventWithTheValidationFailureRecord(t *testing.T) {
	stdout := &stdoutBuffer{}
	log := New(Environment{}, Options{Stdout: stdout})

	log.Emit(Info, protocol.Event{Event: "control.secret.example", Outcome: "ready"})

	lines := stdout.lines(t)
	if len(lines) != 1 || lines[0]["event"] != "control.service.failed" || lines[0]["errorType"] != "OperationalEventValidationError" {
		t.Fatalf("lines = %v", lines)
	}
}

func TestLoggerLabelsEachStdoutLineWithTheLevelNameRailwayReads(t *testing.T) {
	stdout := &stdoutBuffer{}
	at := time.Date(2026, 12, 8, 9, 10, 11, 123_456_789, time.UTC)
	log := New(Environment{}, Options{Stdout: stdout, Now: func() time.Time { return at }})

	log.Emit(Info, protocol.Event{Event: "control.service.started", Outcome: "ready"})
	log.Emit(Error, protocol.Event{
		Event: "control.dispatch.failed", Kind: "pdf", Outcome: "failed", FailureCode: "service_unavailable",
	})
	log.Emit(Info, protocol.Event{
		Event: "control.http.completed", HTTPMethod: "GET", HTTPRoute: protocol.UnmatchedRoute, HTTPStatusCode: 404,
		DurationMs: count(0), RequestID: "req-1",
	})
	shutdown(t, log)

	raw := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	want := []string{
		`{"level":"info","time":1796721011123,"service":"shutter-control","event":"control.service.started","outcome":"ready"}`,
		`{"level":"error","time":1796721011123,"service":"shutter-control","event":"control.dispatch.failed","kind":"pdf","outcome":"failed","failureCode":"service_unavailable"}`,
		`{"level":"info","time":1796721011123,"service":"shutter-control","event":"control.http.completed","durationMs":0,"requestId":"req-1","httpMethod":"GET","httpRoute":"<unmatched>","httpStatusCode":404}`,
	}
	if len(raw) != len(want) {
		t.Fatalf("stdout = %q", raw)
	}
	for index := range want {
		if raw[index] != want[index] {
			t.Errorf("line %d =\n%s\nwant\n%s", index, raw[index], want[index])
		}
	}
}

// The expected document has the shape the Node Control's exporter
// (@opentelemetry/exporter-logs-otlp-http 0.302, JSON, gzip) was observed to
// send for the same two events, key for key.
func TestLoggerExportsGzipCompressedOTLPRecordsWithTheMatchingSeverity(t *testing.T) {
	collecting := newCollector(t)
	stdout := &stdoutBuffer{}
	at := time.Date(2026, 12, 8, 9, 10, 11, 123_000_000, time.UTC)
	environment := collecting.environment()
	environment.RailwayGitCommitSHA = "0481125"
	environment.RailwayEnvironmentName = "production"
	environment.RailwayReplicaID = "replica-1"
	environment.RailwayReplicaRegion = "europe-west4"
	environment.RailwayDeploymentID = "deployment-1"
	log := New(environment, Options{
		Stdout: stdout, Now: func() time.Time { return at }, AllowedOTLPEndpoints: []string{collecting.endpoint()},
	})

	log.Emit(Info, protocol.Event{Event: "control.service.started", Outcome: "ready"})
	log.Emit(Error, protocol.Event{
		Event: "control.dispatch.failed", Kind: "video", Outcome: "failed", FailureCode: "service_unavailable",
		DurationMs: count(12), HTTPStatusCode: 503, ErrorType: "TimeoutError",
	})
	shutdown(t, log)

	exports := collecting.exports()
	if len(exports) != 1 {
		t.Fatalf("received %d exports", len(exports))
	}
	received := exports[0]
	if received.path != "/api/default/v1/logs" ||
		received.header.Get("Content-Encoding") != "gzip" || received.header.Get("Content-Type") != "application/json" ||
		received.header.Get("Authorization") != "Basic dXNlcjpwYXNzd29yZA==" || received.header.Get("Stream-Name") != "default" {
		t.Fatalf("request = %s %v", received.path, received.header)
	}

	want := `{"resourceLogs":[{"resource":{"attributes":[` +
		`{"key":"service.name","value":{"stringValue":"shutter-control"}},` +
		`{"key":"service.namespace","value":{"stringValue":"shutter"}},` +
		`{"key":"service.version","value":{"stringValue":"0481125"}},` +
		`{"key":"deployment.environment.name","value":{"stringValue":"production"}},` +
		`{"key":"service.instance.id","value":{"stringValue":"replica-1"}},` +
		`{"key":"cloud.region","value":{"stringValue":"europe-west4"}},` +
		`{"key":"railway.deployment.id","value":{"stringValue":"deployment-1"}}]},` +
		`"scopeLogs":[{"scope":{"name":"shutter-control","version":"0.1.0"},"logRecords":[` +
		`{"timeUnixNano":"1796721011123000000","observedTimeUnixNano":"1796721011123000000","severityNumber":9,"severityText":"INFO",` +
		`"body":{"stringValue":"control.service.started"},"eventName":"control.service.started","attributes":[` +
		`{"key":"event.name","value":{"stringValue":"control.service.started"}},` +
		`{"key":"shutter.outcome","value":{"stringValue":"ready"}}]},` +
		`{"timeUnixNano":"1796721011123000000","observedTimeUnixNano":"1796721011123000000","severityNumber":17,"severityText":"ERROR",` +
		`"body":{"stringValue":"control.dispatch.failed"},"eventName":"control.dispatch.failed","attributes":[` +
		`{"key":"event.name","value":{"stringValue":"control.dispatch.failed"}},` +
		`{"key":"shutter.preview.kind","value":{"stringValue":"video"}},` +
		`{"key":"shutter.duration_ms","value":{"intValue":12}},` +
		`{"key":"shutter.outcome","value":{"stringValue":"failed"}},` +
		`{"key":"shutter.failure.code","value":{"stringValue":"service_unavailable"}},` +
		`{"key":"http.response.status_code","value":{"intValue":503}},` +
		`{"key":"error.type","value":{"stringValue":"TimeoutError"}}]}]}]}]}`
	if string(received.body) != want {
		t.Fatalf("export =\n%s\nwant\n%s", received.body, want)
	}
}

func TestEveryEventFieldHasItsSemanticConventionName(t *testing.T) {
	hash := strings.Repeat("a", 43)
	attributes := eventAttributes(protocol.Event{
		Event: "control.http.completed", SourceHash: hash, ProcessingTokenHash: hash, Kind: "pdf",
		ExecutionCycle: count(2), AttemptNumber: count(3), DurationMs: count(4), Outcome: "ready",
		FailureCode: "stale_attempt", Count: count(5), RequestID: "req-1", HTTPMethod: "POST",
		HTTPRoute: "/healthz", HTTPStatusCode: 200, ErrorType: "Error", Features: "jobs=DATABASE_URL",
	})

	got := make([]string, len(attributes))
	for index, attribute := range attributes {
		got[index] = attribute.Key
	}
	want := []string{
		"event.name", "shutter.source.hash", "shutter.processing_token.hash", "shutter.preview.kind",
		"shutter.execution.cycle", "shutter.attempt.number", "shutter.duration_ms", "shutter.outcome",
		"shutter.failure.code", "shutter.count", "request.id", "http.request.method", "http.route",
		"http.response.status_code", "error.type", "shutter.features",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("attributes = %v", got)
	}
}

func TestResourceNamesTheDevelopmentEnvironmentAndTheBuildVersionByDefault(t *testing.T) {
	values := func(attributes []attribute) map[string]string {
		named := map[string]string{}
		for _, attribute := range attributes {
			named[attribute.Key] = *attribute.Value.StringValue
		}

		return named
	}

	plain := values(resourceAttributes(Environment{}, "1.2.3"))
	if len(plain) != 4 || plain["service.version"] != "1.2.3" || plain["deployment.environment.name"] != "development" {
		t.Fatalf("resource = %v", plain)
	}

	node := values(resourceAttributes(Environment{NodeEnv: "production"}, "1.2.3"))
	if node["deployment.environment.name"] != "production" {
		t.Fatalf("resource = %v", node)
	}
}

func TestExporterSendsAFullBatchAtOnceAndTheRestOnShutdown(t *testing.T) {
	collecting := newCollector(t)
	log := New(collecting.environment(), Options{
		Stdout: io.Discard, BatchDelay: time.Hour, AllowedOTLPEndpoints: []string{collecting.endpoint()},
	})

	for range maxExportBatchSize + 88 {
		log.Emit(Info, protocol.Event{Event: "control.job.submitted", Outcome: "accepted"})
	}
	// The batch delay is an hour: only a full batch can have left.
	eventually(t, "the full batch", func() bool { return len(collecting.records(t)) == maxExportBatchSize })
	if len(collecting.exports()) != 1 {
		t.Fatalf("received %d exports", len(collecting.exports()))
	}

	shutdown(t, log)
	if total := len(collecting.records(t)); total != maxExportBatchSize+88 {
		t.Fatalf("received %d records", total)
	}
}

func TestExporterWaitsTheBatchDelayForAPartialBatch(t *testing.T) {
	collecting := newCollector(t)
	log := New(collecting.environment(), Options{
		Stdout: io.Discard, BatchDelay: 30 * time.Millisecond, AllowedOTLPEndpoints: []string{collecting.endpoint()},
	})
	defer shutdown(t, log)

	for range 3 {
		log.Emit(Info, protocol.Event{Event: "control.job.submitted", Outcome: "accepted"})
	}
	eventually(t, "the delayed batch", func() bool { return len(collecting.records(t)) == 3 })
	if len(collecting.exports()) != 1 {
		t.Fatalf("three records left in %d exports", len(collecting.exports()))
	}

	log.Emit(Info, protocol.Event{Event: "control.job.submitted", Outcome: "accepted"})
	eventually(t, "the next batch", func() bool { return len(collecting.records(t)) == 4 })
}

func TestEmitNeverBlocksAndDropsFromTheExportWhatTheQueueCannotHold(t *testing.T) {
	collecting := newCollector(t)
	collecting.hold = make(chan struct{})
	stdout := &stdoutBuffer{}
	log := New(collecting.environment(), Options{
		Stdout: stdout, BatchDelay: time.Hour, AllowedOTLPEndpoints: []string{collecting.endpoint()},
	})

	emit := func(times int) {
		for range times {
			log.Emit(Info, protocol.Event{Event: "control.job.submitted", Outcome: "accepted"})
		}
	}

	// The first full batch leaves the queue and hangs at the endpoint.
	emit(maxExportBatchSize)
	eventually(t, "the first export to start", func() bool { return len(collecting.exports()) == 1 })

	// The queue now fills; ten more than it holds are dropped. None of this
	// waits for the endpoint, which is still holding the first export.
	finished := make(chan struct{})
	go func() {
		emit(maxQueueSize + 10)
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("Emit blocked on a hung endpoint")
	}

	close(collecting.hold)
	shutdown(t, log)

	if total := len(collecting.records(t)); total != maxExportBatchSize+maxQueueSize {
		t.Fatalf("exported %d records, want %d", total, maxExportBatchSize+maxQueueSize)
	}
	if lines := len(stdout.lines(t)); lines != maxExportBatchSize+maxQueueSize+10 {
		t.Fatalf("stdout has %d lines; a record dropped from the export must still be logged", lines)
	}
}

func TestExporterResendsABatchTheEndpointCouldNotTake(t *testing.T) {
	previous := retryBackoff
	retryBackoff = time.Millisecond
	defer func() { retryBackoff = previous }()

	collecting := newCollector(t)
	collecting.answer = func(call int) int {
		if call == 1 {
			return http.StatusServiceUnavailable
		}

		return http.StatusOK
	}
	stdout := &stdoutBuffer{}
	log := New(collecting.environment(), Options{
		Stdout: stdout, BatchDelay: time.Millisecond, AllowedOTLPEndpoints: []string{collecting.endpoint()},
	})

	log.Emit(Info, protocol.Event{Event: "control.service.started", Outcome: "ready"})
	shutdown(t, log)

	exports := collecting.exports()
	if len(exports) != 2 || !bytes.Equal(exports[0].body, exports[1].body) {
		t.Fatalf("received %d exports", len(exports))
	}
	if strings.Contains(stdout.String(), "control.telemetry.export_failed") {
		t.Fatal("a resent export that succeeded was reported as failed")
	}
}

func TestExporterReportsFailuresAtMostOnceAMinuteWithTheirCount(t *testing.T) {
	collecting := newCollector(t)
	collecting.answer = func(int) int { return http.StatusUnauthorized }
	stdout := &stdoutBuffer{}

	var now atomic.Int64
	now.Store(time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC).UnixNano())
	log := New(collecting.environment(), Options{
		Stdout: stdout, BatchDelay: time.Millisecond, AllowedOTLPEndpoints: []string{collecting.endpoint()},
		Now: func() time.Time { return time.Unix(0, now.Load()) },
	})
	defer shutdown(t, log)

	failureLines := func() []map[string]any {
		failures := []map[string]any{}
		for _, line := range stdout.lines(t) {
			if line["event"] == "control.telemetry.export_failed" {
				failures = append(failures, line)
			}
		}

		return failures
	}
	emitAndWait := func(exports int) {
		log.Emit(Info, protocol.Event{Event: "control.service.started", Outcome: "ready"})
		eventually(t, "the export", func() bool { return len(collecting.exports()) == exports })
	}

	// A refusal is not resent, and the first failure is reported at once.
	emitAndWait(1)
	eventually(t, "the first report", func() bool { return len(failureLines()) == 1 })
	if first := failureLines()[0]; first["count"] != float64(1) || first["level"] != "error" ||
		first["outcome"] != "failed" || first["failureCode"] != "service_unavailable" {
		t.Fatalf("first report = %v", first)
	}

	// Two more failures inside the minute are counted, not reported.
	emitAndWait(2)
	now.Add(int64(59 * time.Second))
	emitAndWait(3)
	time.Sleep(20 * time.Millisecond)
	if reports := len(failureLines()); reports != 1 {
		t.Fatalf("%d reports inside one minute", reports)
	}

	// The next failure after the minute reports all three.
	now.Add(int64(time.Second))
	emitAndWait(4)
	eventually(t, "the second report", func() bool { return len(failureLines()) == 2 })
	if second := failureLines()[1]; second["count"] != float64(3) {
		t.Fatalf("second report = %v", second)
	}
	if strings.Contains(stdout.String(), "401") || strings.Contains(stdout.String(), "127.0.0.1") {
		t.Fatal("the failure report describes the endpoint or its answer")
	}
}

func TestExporterDoesNotFollowARedirect(t *testing.T) {
	collecting := newCollector(t)
	elsewhere := newCollector(t)
	collecting.server.Config.Handler = http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		http.Redirect(response, request, elsewhere.endpoint(), http.StatusTemporaryRedirect)
	})
	stdout := &stdoutBuffer{}
	log := New(collecting.environment(), Options{
		Stdout: stdout, BatchDelay: time.Millisecond, AllowedOTLPEndpoints: []string{collecting.endpoint()},
	})

	log.Emit(Info, protocol.Event{Event: "control.service.started", Outcome: "ready"})
	shutdown(t, log)

	if len(elsewhere.exports()) != 0 {
		t.Fatal("the export, with its credential, followed a redirect")
	}
	if !strings.Contains(stdout.String(), "control.telemetry.export_failed") {
		t.Fatal("a redirected export was not reported as failed")
	}
}

func TestShutdownIsBoundedByItsContextAndSafeToRepeat(t *testing.T) {
	collecting := newCollector(t)
	collecting.hold = make(chan struct{})
	defer close(collecting.hold)
	stdout := &stdoutBuffer{}
	log := New(collecting.environment(), Options{
		Stdout: stdout, BatchDelay: time.Hour, AllowedOTLPEndpoints: []string{collecting.endpoint()},
	})

	log.Emit(Info, protocol.Event{Event: "control.service.stopping", Outcome: "accepted"})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	if err := log.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown against a hung endpoint returned %v", err)
	}
	if time.Since(started) > 3*time.Second {
		t.Fatal("Shutdown outlived its context")
	}

	// The flush is over; a second call has nothing left to wait for.
	if err := log.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}

	// After shutdown an event is logged but no longer exported.
	before := len(collecting.exports())
	log.Emit(Info, protocol.Event{Event: "control.service.started", Outcome: "ready"})
	time.Sleep(20 * time.Millisecond)
	if len(collecting.exports()) != before || !strings.Contains(stdout.String(), "control.service.started") {
		t.Fatal("an event after shutdown was exported, or was not logged")
	}
}

func TestShutdownWithoutAnExportDestinationReturnsAtOnce(t *testing.T) {
	log := New(Environment{}, Options{Stdout: io.Discard})
	if err := log.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := log.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}
