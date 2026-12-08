package parity

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"shutter/internal/protocol"
)

// A toy service with the things a Control answer can carry that differ from
// run to run: a request ID on every response, issued secrets, a clock, and
// capabilities it verifies. The scenarios below are written by hand against
// it, the way the recorder writes the real one against the Node Control.

const (
	uuidPattern  = "^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$"
	tokenPattern = "^tok_[0-9a-f]{32}$"
	keyPattern   = "^[A-Za-z0-9_-]{43}$"
)

func randomHex(t testing.TB, bytes int) string {
	t.Helper()
	raw := make([]byte, bytes)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}

	return hex.EncodeToString(raw)
}

func randomUUID(t testing.TB) string {
	t.Helper()
	text := randomHex(t, 16)

	return text[0:8] + "-" + text[8:12] + "-4" + text[13:16] + "-a" + text[17:20] + "-" + text[20:32]
}

type toy struct {
	t testing.TB

	mu      sync.Mutex
	now     time.Time
	key     []byte
	tokens  map[string]int
	settled int
	// broken names one answer to get wrong, to give the replay something to report.
	broken string
}

func newToy(t testing.TB) *toy {
	return &toy{t: t, tokens: map[string]int{}}
}

func (service *toy) setTime(now time.Time) {
	service.mu.Lock()
	defer service.mu.Unlock()
	service.now = now
}

func (service *toy) settle() {
	service.mu.Lock()
	defer service.mu.Unlock()
	service.settled++
}

func writeJSON(response http.ResponseWriter, status int, body string) {
	response.Header().Set("content-type", "application/json")
	response.WriteHeader(status)
	_, _ = io.WriteString(response, body)
}

func (service *toy) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	service.mu.Lock()
	defer service.mu.Unlock()

	requestID := randomUUID(service.t)
	response.Header().Set("x-request-id", requestID)

	switch request.Method + " " + request.URL.Path {
	case "GET /time", "HEAD /time":
		writeJSON(response, 200, fmt.Sprintf(`{"now":%q}`, service.now.UTC().Format("2006-01-02T15:04:05.000Z")))
	case "POST /keys":
		service.key = make([]byte, 32)
		if _, err := rand.Read(service.key); err != nil {
			service.t.Error(err)
		}
		status := 201
		if service.broken == "status" {
			status = 200
		}
		echoed := requestID
		if service.broken == "requestId" {
			echoed = randomUUID(service.t)
		}
		writeJSON(response, status, fmt.Sprintf(`{"keyId":"k1","secret":%q,"requestId":%q}`,
			protocol.EncodeBase64URL(service.key), echoed))
	case "PUT /jobs":
		var submission struct {
			Capability string `json:"capability"`
		}
		if err := json.NewDecoder(request.Body).Decode(&submission); err != nil {
			writeJSON(response, 400, `{"error":{"code":"request_invalid"}}`)
			return
		}
		sourceID := "video-1"
		claims, err := protocol.VerifySourceCapability(submission.Capability, protocol.VerifyCapabilityOptions{
			SpaceID:              "toy-space",
			ExpectedPurpose:      protocol.PurposePreviewJob,
			Keys:                 protocol.CapabilityKeyMap{"k1": service.key},
			Now:                  service.now.Unix(),
			AllowedSourceOrigins: []protocol.SourceOriginRule{{Origin: "https://uploads.example.com"}},
			ExpectedSourceID:     &sourceID,
			ExpectedKind:         protocol.KindVideo,
		})
		if err != nil {
			code, _ := protocol.CodeOf(err)
			response.Header().Set("cache-control", "private, no-store")
			writeJSON(response, 400, fmt.Sprintf(`{"error":{"code":%q}}`, code))
			return
		}
		response.Header().Set("location", "/jobs")
		response.Header().Set("retry-after", "5")
		writeJSON(response, 202, fmt.Sprintf(`{"status":"pending","locator":%q}`, claims.Locator))
	case "POST /tokens":
		token := "tok_" + randomHex(service.t, 16)
		service.tokens[token] = 0
		generation := len(service.tokens)
		if service.broken == "order" {
			writeJSON(response, 201, fmt.Sprintf(`{"secret":%q,"generation":%d,"prefix":%q}`, token, generation, token[:8]))
			return
		}
		writeJSON(response, 201, fmt.Sprintf(`{"generation":%d,"prefix":%q,"secret":%q}`, generation, token[:8], token))
	case "GET /whoami":
		token := strings.TrimPrefix(request.Header.Get("authorization"), "Bearer ")
		uses, known := service.tokens[token]
		if !known {
			response.Header().Set("www-authenticate", "Bearer")
			writeJSON(response, 401, `{"error":{"code":"unauthorized"}}`)
			return
		}
		service.tokens[token] = uses + 1
		prefix := token[:8]
		if service.broken == "prefix" {
			prefix = "tok_0000"
		}
		if service.broken == "header" {
			response.Header().Set("cache-control", "no-cache")
			response.Header().Set("x-extra", "1")
		} else {
			response.Header().Set("cache-control", "private, no-store")
		}
		writeJSON(response, 200, fmt.Sprintf(`{"prefix":%q,"uses":%d,"note":"a \"quoted\" / slashed value"}`, prefix, uses+1))
	case "POST /length":
		body, _ := io.ReadAll(request.Body)
		writeJSON(response, 200, fmt.Sprintf(`{"bytes":%d}`, len(body)))
	case "GET /icon":
		response.Header().Set("content-type", "image/x-icon")
		_, _ = response.Write([]byte{0x00, 0x00, 0x01, 0x00, 0xff, 0xfe})
	case "GET /empty":
		response.WriteHeader(204)
	default:
		if service.broken == "plain" {
			writeJSON(response, 404, `{"error":{"code":"not_found"}}`)
			return
		}
		response.Header().Set("content-type", "text/plain; charset=UTF-8")
		response.WriteHeader(404)
		_, _ = io.WriteString(response, "404 Not Found")
	}
}

var toyStart = time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

func text(value string) *string { return &value }

func jsonBody(value string) *Body { return &Body{Encoding: EncodingJSON, Text: value} }

// toyScenario is a recording of the toy: every kind of step the real scenario has.
func toyScenario() Scenario {
	jsonType := map[string]string{"content-type": "application/json", "x-request-id": "{{requestId}}"}
	at := func(seconds int) time.Time { return toyStart.Add(time.Duration(seconds) * time.Second) }
	claims := MintClaims{
		SpaceID:   "toy-space",
		SourceID:  "video-1",
		Purpose:   "preview_job",
		IssuedAt:  at(3).Unix() - 5,
		ExpiresAt: at(3).Unix() + 600,
		Kind:      "video",
		Locator:   "https://uploads.example.com/clip.mp4",
	}

	return Scenario{
		Format: Format,
		Config: Config{
			StartsAt:               toyStart,
			Host:                   "toy.parity.test",
			IgnoredResponseHeaders: []string{"connection", "content-length", "date", "transfer-encoding"},
			DatabaseVariable:       "DATABASE_URL",
			DatabasePlaceholder:    "<database>",
			Captures: []Capture{
				{From: FromHeader, Name: "x-request-id", Variable: "requestId", Pattern: uuidPattern, Local: true},
			},
			Apps: map[string]App{
				"toy":   {Environment: map[string]string{"DATABASE_URL": "<database>", "TOKEN": "secret"}},
				"other": {Environment: map[string]string{"TOKEN": "other"}},
			},
		},
		Steps: []Step{
			{
				Name: "time", App: "toy", At: at(1),
				Request:  Request{Method: "GET", Target: "/time"},
				Response: Response{Status: 200, Headers: jsonType, Body: jsonBody(`{"now":"2026-08-15T12:00:01.000Z"}`)},
			},
			{
				Name: "time: HEAD", App: "toy", At: at(2),
				Request:  Request{Method: "HEAD", Target: "/time"},
				Response: Response{Status: 200, Headers: jsonType},
			},
			{
				Name: "issue a key", App: "toy", At: at(3),
				Request: Request{Method: "POST", Target: "/keys", Body: text("")},
				Response: Response{Status: 201, Headers: jsonType,
					Body: jsonBody(`{"keyId":"k1","secret":"{{key}}","requestId":"{{requestId}}"}`)},
				Captures: []Capture{
					{From: FromBody, Pointer: "/secret", Variable: "key", Pattern: keyPattern},
					{From: FromBody, Pointer: "/requestId", Variable: "requestId", Local: true},
				},
			},
			{
				Name: "submit a job under a minted capability", App: "toy", At: at(4),
				Mint: []Mint{{Variable: "capability", KeyID: "k1", Key: "{{key}}", Claims: claims}},
				Request: Request{Method: "PUT", Target: "/jobs",
					Headers: [][2]string{{"content-type", "application/json"}},
					Body:    text(`{"capability":"{{capability}}"}`)},
				Response: Response{Status: 202,
					Headers: map[string]string{"content-type": "application/json", "location": "/jobs", "retry-after": "5", "x-request-id": "{{requestId}}"},
					Body:    jsonBody(`{"status":"pending","locator":"https://uploads.example.com/clip.mp4"}`)},
			},
			{
				Name: "submit a job under a tampered capability", App: "toy", At: at(5),
				Mint: []Mint{{Variable: "tampered", KeyID: "k1", Key: "{{key}}", Claims: claims, Tamper: true}},
				Request: Request{Method: "PUT", Target: "/jobs",
					Headers: [][2]string{{"content-type", "application/json"}},
					Body:    text(`{"capability":"{{tampered}}"}`)},
				Response: Response{Status: 400,
					Headers: map[string]string{"cache-control": "private, no-store", "content-type": "application/json", "x-request-id": "{{requestId}}"},
					Body:    jsonBody(`{"error":{"code":"authentication_failed"}}`)},
			},
			{
				Name: "issue a token", App: "toy", At: at(6),
				Request: Request{Method: "POST", Target: "/tokens"},
				Response: Response{Status: 201, Headers: jsonType,
					Body: jsonBody(`{"generation":{{generation}},"prefix":"{{prefix}}","secret":"{{token}}"}`)},
				Captures: []Capture{
					{From: FromBody, Pointer: "/generation", Variable: "generation", Pattern: "^[1-9][0-9]*$"},
					{From: FromBody, Pointer: "/prefix", Variable: "prefix", Pattern: "^tok_[0-9a-f]{4}$"},
					{From: FromBody, Pointer: "/secret", Variable: "token", Pattern: tokenPattern},
				},
			},
			{
				Name: "use the token", App: "toy", At: at(7),
				Request: Request{Method: "GET", Target: "/whoami?generation={{generation}}",
					Headers: [][2]string{{"authorization", "Bearer {{token}}"}}},
				Response: Response{Status: 200,
					Headers: map[string]string{"cache-control": "private, no-store", "content-type": "application/json", "x-request-id": "{{requestId}}"},
					Body:    jsonBody(`{"prefix":"{{prefix}}","uses":1,"note":"a \"quoted\" / slashed value"}`)},
				Captures: []Capture{{From: FromBody, Pointer: "/prefix", Variable: "prefix"}},
			},
			{
				Name: "use no token", App: "toy", At: at(8),
				Request: Request{Method: "GET", Target: "/whoami"},
				Response: Response{Status: 401,
					Headers: map[string]string{"content-type": "application/json", "www-authenticate": "Bearer", "x-request-id": "{{requestId}}"},
					Body:    jsonBody(`{"error":{"code":"unauthorized"}}`)},
			},
			{
				Name: "a padded body", App: "toy", At: at(9),
				Request:  Request{Method: "POST", Target: "/length", Body: text(`{"a":1}`), BodyPadding: 40_000},
				Response: Response{Status: 200, Headers: jsonType, Body: jsonBody(`{"bytes":40007}`)},
			},
			{
				Name: "a binary body", App: "toy", At: at(10),
				Request: Request{Method: "GET", Target: "/icon"},
				Response: Response{Status: 200,
					Headers: map[string]string{"content-type": "image/x-icon", "x-request-id": "{{requestId}}"},
					Body:    &Body{Encoding: EncodingBase64, Text: "AAABAP/+"}},
			},
			{
				Name: "no body", App: "toy", At: at(11),
				Request:  Request{Method: "GET", Target: "/empty"},
				Response: Response{Status: 204, Headers: map[string]string{"x-request-id": "{{requestId}}"}},
			},
			{
				Name: "a text body", App: "toy", At: at(12),
				Request: Request{Method: "GET", Target: "/nope"},
				Response: Response{Status: 404,
					Headers: map[string]string{"content-type": "text/plain; charset=UTF-8", "x-request-id": "{{requestId}}"},
					Body:    &Body{Encoding: EncodingText, Text: "404 Not Found"}},
			},
		},
	}
}

func (service *toy) harness() Harness {
	return Harness{
		Handlers: map[string]http.Handler{"toy": service},
		SetTime:  service.setTime,
		Settle:   service.settle,
	}
}

// newListener serves a handler on a loopback port of its own.
func newListener(t *testing.T, handler http.Handler) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	return listener.Addr().String()
}

// problemsOf runs a scenario against a toy and returns the problems by step name.
func problemsOf(t *testing.T, scenario Scenario, harness Harness) map[string][]string {
	t.Helper()
	report, err := scenario.Run(harness)
	if err != nil {
		t.Fatal(err)
	}

	problems := map[string][]string{}
	for _, mismatch := range report.Mismatches {
		problems[mismatch.Step] = mismatch.Problems
	}

	return problems
}

func TestReplayMatchesAFaithfulService(t *testing.T) {
	scenario := toyScenario()
	service := newToy(t)

	report, err := scenario.Run(service.harness())
	if err != nil {
		t.Fatal(err)
	}
	for _, mismatch := range report.Mismatches {
		t.Errorf("%s", mismatch)
	}
	if report.Replayed != len(scenario.Steps) || report.Stopped {
		t.Errorf("replayed %d of %d steps, stopped=%v", report.Replayed, len(scenario.Steps), report.Stopped)
	}
	if service.settled != len(scenario.Steps) {
		t.Errorf("settle was called %d times for %d steps", service.settled, len(scenario.Steps))
	}
}

func TestReplayIsStableAcrossRuns(t *testing.T) {
	// Every volatile value differs between the two runs; the scenario still holds.
	scenario := toyScenario()
	for range 2 {
		if problems := problemsOf(t, scenario, newToy(t).harness()); len(problems) > 0 {
			t.Fatalf("a faithful service differed: %v", problems)
		}
	}
}

func TestReplayAgainstAListeningServer(t *testing.T) {
	scenario := toyScenario()
	service := newToy(t)
	listener := newListener(t, service)

	harness := service.harness()
	harness.Handlers = nil
	harness.Addresses = map[string]string{"toy": listener}
	if problems := problemsOf(t, scenario, harness); len(problems) > 0 {
		t.Fatalf("a faithful service differed: %v", problems)
	}
}

func TestReplayReportsEveryKindOfDifference(t *testing.T) {
	cases := []struct {
		name string
		// broken changes how the toy answers; edit changes what the scenario expects.
		broken string
		edit   func(scenario *Scenario)
		step   string
		want   []string
		// cascades is set when a later step depends on what this one failed to capture.
		cascades bool
	}{
		{
			name:   "status",
			broken: "status",
			step:   "issue a key",
			want:   []string{"status: want 201, got 200"},
		},
		{
			name:   "header value and unexpected header",
			broken: "header",
			step:   "use the token",
			want: []string{
				`header cache-control: want "private, no-store", got "no-cache"`,
				`header x-extra: want none, got "1"`,
			},
		},
		{
			name: "missing header",
			edit: func(scenario *Scenario) {
				scenario.Steps[0].Response.Headers = map[string]string{
					"content-type": "application/json", "x-request-id": "{{requestId}}", "retry-after": "5",
				}
			},
			step: "time",
			want: []string{`header retry-after: want "5", got none`},
		},
		{
			name:   "body bytes: key order",
			broken: "order",
			step:   "issue a token",
			want:   []string{"body differs at byte 2 (want "},
		},
		{
			name:   "a captured value that changed",
			broken: "prefix",
			step:   "use the token",
			want:   []string{`body /prefix: {{prefix}} is "tok_0000" here, but was "tok_`},
		},
		{
			name: "a captured value of the wrong shape",
			edit: func(scenario *Scenario) {
				scenario.Steps[5].Captures[2].Pattern = "^shutter_api_"
			},
			step: "issue a token",
			want: []string{`body /secret: {{token}} is "tok_`, "which does not match ^shutter_api_"},
		},
		{
			name: "a capture with nothing to capture",
			edit: func(scenario *Scenario) {
				scenario.Steps[5].Captures[2].Pointer = "/token"
			},
			step:     "issue a token",
			want:     []string{"body: no string or number at /token to capture as {{token}}", "body differs at byte"},
			cascades: true,
		},
		{
			name: "a body where none was recorded",
			edit: func(scenario *Scenario) {
				scenario.Steps[11].Response.Body = nil
			},
			step: "a text body",
			want: []string{`body: want none, got 13 bytes: "404 Not Found"`},
		},
		{
			name:   "an edited expectation the service meets",
			broken: "plain",
			edit: func(scenario *Scenario) {
				scenario.Steps[11].Response.Body = jsonBody(`{"error":{"code":"not_found"}}`)
				scenario.Steps[11].Response.Headers["content-type"] = "application/json"
			},
			step: "a text body",
			want: nil,
		},
		{
			name: "JSON expected, text sent",
			edit: func(scenario *Scenario) {
				scenario.Steps[11].Response.Body = jsonBody(`{"error":{"code":"not_found"}}`)
			},
			step: "a text body",
			want: []string{`body: want JSON, got 13 bytes that are not: "404 Not Found"`},
		},
		{
			name: "a binary body",
			edit: func(scenario *Scenario) {
				scenario.Steps[9].Response.Body.Text = "AAABAP/9"
			},
			step: "a binary body",
			want: []string{"body differs at byte 5 (want 6 bytes, got 6):"},
		},
		{
			name: "the clock",
			edit: func(scenario *Scenario) {
				scenario.Steps[0].At = scenario.Steps[0].At.Add(500 * time.Millisecond)
			},
			step: "time",
			want: []string{"body differs at byte 28", `want "{\"now\":\"2026-08-15T12:00:01.000Z\"}"`, `got  "{\"now\":\"2026-08-15T12:00:01.500Z\"}"`},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			scenario := toyScenario()
			if test.edit != nil {
				test.edit(&scenario)
			}
			service := newToy(t)
			service.broken = test.broken

			problems := problemsOf(t, scenario, service.harness())
			got := strings.Join(problems[test.step], "\n")
			if len(test.want) == 0 {
				if len(problems) != 0 {
					t.Fatalf("want no difference, got %v", problems)
				}
				return
			}
			for _, want := range test.want {
				if !strings.Contains(got, want) {
					t.Errorf("step %q: want a problem containing\n  %s\ngot\n  %s", test.step, want, got)
				}
			}
			// One broken answer is one differing step: nothing else is dragged down with it.
			if len(problems) != 1 && !test.cascades {
				t.Errorf("want only %q to differ, got %v", test.step, problems)
			}
		})
	}
}

func TestALocalCaptureLastsOneStep(t *testing.T) {
	// The request ID a body repeats must be the one in the header of the same response.
	scenario := toyScenario()
	service := newToy(t)
	service.broken = "requestId"
	problems := problemsOf(t, scenario, service.harness())
	got := strings.Join(problems["issue a key"], "\n")
	if len(problems) != 1 || !strings.Contains(got, "body /requestId: {{requestId}} is ") {
		t.Fatalf("want the body's request ID held to the header's, got %v", problems)
	}

	// Bound for the whole scenario instead, the variable would pin every
	// later request ID to the first one.
	scenario = toyScenario()
	scenario.Config.Captures[0].Local = false
	problems = problemsOf(t, scenario, newToy(t).harness())
	if len(problems) != len(scenario.Steps)-1 {
		t.Fatalf("want every step after the first to differ, got %d of %d", len(problems), len(scenario.Steps))
	}
}

func TestAStepThatNeedsAnUnboundVariableIsNotSent(t *testing.T) {
	scenario := toyScenario()
	service := newToy(t)
	service.broken = "plain"
	// The key is never captured: the toy answers the key request with a 404.
	scenario.Steps[2].Request.Target = "/missing"

	problems := problemsOf(t, scenario, service.harness())
	for _, step := range []string{"submit a job under a minted capability", "submit a job under a tampered capability"} {
		got := strings.Join(problems[step], "\n")
		if !strings.Contains(got, "not sent: capability") || !strings.Contains(got, "{{key}} is not bound") {
			t.Errorf("step %q: want it reported as not sent for want of {{key}}, got %q", step, got)
		}
	}
	if _, differed := problems["issue a token"]; differed {
		t.Errorf("a step that does not need the key should still be replayed: %v", problems["issue a token"])
	}
}

func TestReplayStopsAfterMaxMismatches(t *testing.T) {
	scenario := toyScenario()
	for index := range scenario.Steps {
		scenario.Steps[index].Response.Status = 299
	}

	harness := newToy(t).harness()
	harness.MaxMismatches = 3
	report, err := scenario.Run(harness)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Mismatches) != 3 || report.Replayed != 3 || !report.Stopped {
		t.Fatalf("want 3 mismatches from 3 steps and a stop, got %d from %d, stopped=%v",
			len(report.Mismatches), report.Replayed, report.Stopped)
	}

	harness = newToy(t).harness()
	report, err = scenario.Run(harness)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Mismatches) != len(scenario.Steps) || report.Stopped {
		t.Fatalf("want every step reported without a limit, got %d, stopped=%v", len(report.Mismatches), report.Stopped)
	}
}

func TestSkippedStepsAreNotSent(t *testing.T) {
	scenario := toyScenario()
	service := newToy(t)
	harness := service.harness()
	harness.Skip = map[string]string{"a text body": "the Go mux answers unknown paths with a problem document"}
	service.broken = "plain"

	report, err := scenario.Run(harness)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Mismatches) != 0 || !reflect.DeepEqual(report.Skipped, []string{"a text body"}) {
		t.Fatalf("want one skip and no mismatch, got %v and %v", report.Skipped, report.Mismatches)
	}
	if report.Replayed != len(scenario.Steps)-1 {
		t.Fatalf("replayed %d steps, want %d", report.Replayed, len(scenario.Steps)-1)
	}

	harness.Skip = map[string]string{"a step that was renamed": "stale"}
	if _, err := scenario.Run(harness); err == nil || !strings.Contains(err.Error(), "which is not a step") {
		t.Fatalf("a skip that names no step should be refused, got %v", err)
	}
}

func TestRunNeedsEveryAppAStepUses(t *testing.T) {
	scenario := toyScenario()
	scenario.Steps[0].App = "other"

	_, err := scenario.Run(newToy(t).harness())
	if err == nil || !strings.Contains(err.Error(), `no app named "other"`) {
		t.Fatalf("want the missing app named, got %v", err)
	}
}

// recordingTB stands in for *testing.T, to see what Replay reports.
type recordingTB struct {
	logs, errors, fatals []string
}

func (tb *recordingTB) Helper() {}
func (tb *recordingTB) Logf(format string, arguments ...any) {
	tb.logs = append(tb.logs, fmt.Sprintf(format, arguments...))
}
func (tb *recordingTB) Errorf(format string, arguments ...any) {
	tb.errors = append(tb.errors, fmt.Sprintf(format, arguments...))
}
func (tb *recordingTB) Fatalf(format string, arguments ...any) {
	tb.fatals = append(tb.fatals, fmt.Sprintf(format, arguments...))
}

func TestReplayReportsThroughTheTest(t *testing.T) {
	scenario := toyScenario()

	var clean recordingTB
	scenario.Replay(&clean, newToy(t).harness())
	if len(clean.errors)+len(clean.fatals) != 0 {
		t.Fatalf("a faithful service failed the test: %v %v", clean.errors, clean.fatals)
	}

	service := newToy(t)
	service.broken = "status"
	harness := service.harness()
	harness.MaxMismatches = 1
	harness.Skip = map[string]string{"time": "skipped to show the log line"}

	var failing recordingTB
	scenario.Replay(&failing, harness)
	want := []string{
		"step 2 \"issue a key\" (POST /keys on toy):\n  status: want 201, got 200",
		"stopped after 1 differing steps; 2 of 12 steps were sent",
	}
	if !reflect.DeepEqual(failing.errors, want) {
		t.Errorf("errors:\n%q\nwant\n%q", failing.errors, want)
	}
	if !reflect.DeepEqual(failing.logs, []string{`skipped "time": skipped to show the log line`}) {
		t.Errorf("logs: %q", failing.logs)
	}

	var unusable recordingTB
	scenario.Replay(&unusable, Harness{})
	if len(unusable.fatals) != 1 || !strings.Contains(unusable.fatals[0], "serves no app named") {
		t.Errorf("fatals: %q", unusable.fatals)
	}
}

func TestParseRoundTripsAndRefusesWhatItDoesNotKnow(t *testing.T) {
	encoded, err := json.Marshal(toyScenario())
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if problems := problemsOf(t, decoded, newToy(t).harness()); len(problems) > 0 {
		t.Fatalf("the decoded scenario differed: %v", problems)
	}

	unknown := strings.Replace(string(encoded), `"format":1`, `"format":1,"extensions":[]`, 1)
	if _, err := Parse([]byte(unknown)); err == nil || !strings.Contains(err.Error(), "extensions") {
		t.Errorf("an unknown field should be refused, got %v", err)
	}
}

func TestValidateNamesEveryDefect(t *testing.T) {
	cases := []struct {
		name string
		edit func(scenario *Scenario)
		want string
	}{
		{"another format", func(s *Scenario) { s.Format = 2 }, "this engine reads format 1"},
		{"no steps", func(s *Scenario) { s.Steps = nil }, "the scenario has no steps"},
		{"a repeated name", func(s *Scenario) { s.Steps[1].Name = "time" }, "the name is used by an earlier step"},
		{"an unknown app", func(s *Scenario) { s.Steps[0].App = "third" }, `no app named "third"`},
		{"time running backwards", func(s *Scenario) { s.Steps[4].At = toyStart }, "is before the step ahead of it"},
		{"a relative target", func(s *Scenario) { s.Steps[0].Request.Target = "time" }, "a target that starts with /"},
		{"padding without a body", func(s *Scenario) { s.Steps[0].Request.BodyPadding = 4 }, "bodyPadding needs a body"},
		{"an unbound request variable", func(s *Scenario) { s.Steps[0].Request.Target = "/time?token={{token}}" }, "uses {{token}}, which no earlier step binds"},
		{"an unbound mint key", func(s *Scenario) { s.Steps[3].Mint[0].Key = "{{absent}}" }, `mint "capability" uses {{absent}}`},
		{"an unknown encoding", func(s *Scenario) { s.Steps[0].Response.Body.Encoding = "gzip" }, `unknown body encoding "gzip"`},
		{"a capture from nowhere", func(s *Scenario) { s.Steps[2].Captures[0].From = "trailer" }, "neither header nor body"},
		{"a pattern that does not compile", func(s *Scenario) { s.Steps[2].Captures[0].Pattern = "(" }, "the pattern does not compile"},
		{"a pointer that is not one", func(s *Scenario) { s.Steps[2].Captures[0].Pointer = "secret" }, "is not a JSON pointer"},
		{"a capture the body does not mark", func(s *Scenario) { s.Steps[2].Captures[0].Variable = "other" }, "the recorded body has no {{other}}"},
		{"a capture from a text body", func(s *Scenario) {
			s.Steps[11].Captures = []Capture{{From: FromBody, Pointer: "/a", Variable: "a"}}
		}, "captured from a body that is not JSON"},
		{"a header placeholder nothing binds", func(s *Scenario) { s.Steps[0].Response.Headers["location"] = "/jobs/{{job}}" }, "header location expects {{job}}"},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			scenario := toyScenario()
			test.edit(&scenario)
			err := scenario.Validate()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want a defect containing %q, got %v", test.want, err)
			}
		})
	}

	if err := toyScenario().Validate(); err != nil {
		t.Fatalf("the toy scenario should be valid: %v", err)
	}
}

func TestEnvironmentPutsTheDatabaseIn(t *testing.T) {
	config := toyScenario().Config

	environment, err := config.Environment("toy", "postgres://localhost/parity")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"DATABASE_URL": "postgres://localhost/parity", "TOKEN": "secret"}
	if !reflect.DeepEqual(environment, want) {
		t.Errorf("got %v, want %v", environment, want)
	}
	if config.Apps["toy"].Environment["DATABASE_URL"] != "<database>" {
		t.Error("the scenario's own environment was changed")
	}

	other, err := config.Environment("other", "postgres://localhost/parity")
	if err != nil || !reflect.DeepEqual(other, map[string]string{"TOKEN": "other"}) {
		t.Errorf("an app without a database should come back as recorded, got %v, %v", other, err)
	}
	if _, err := config.Environment("third", ""); err == nil {
		t.Error("an unknown app should be an error")
	}
}

func TestScalarsByPointer(t *testing.T) {
	text := []byte(` { "a" : "x\"y\\" , "b/c" : [ 1 , -2.5e+3 , { "d~e" : "" , "f" : null , "g" : true } , [ ] , "é" ] , "h" : { } , "" : 0 } `)

	scalars, err := scalarsByPointer(text)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		raw    string
		value  string
		quoted bool
	}{
		"/a":           {`"x\"y\\"`, `x"y\`, true},
		"/b~1c/0":      {"1", "1", false},
		"/b~1c/1":      {"-2.5e+3", "-2.5e+3", false},
		"/b~1c/2/d~0e": {`""`, "", true},
		"/b~1c/4":      {`"é"`, "é", true},
		"/":            {"0", "0", false},
	}
	if len(scalars) != len(want) {
		t.Errorf("got %d scalars, want %d: %v", len(scalars), len(want), scalars)
	}
	for pointer, expected := range want {
		found, ok := scalars[pointer]
		if !ok {
			t.Errorf("no scalar at %s", pointer)
			continue
		}
		if raw := string(text[found.start:found.end]); raw != expected.raw || found.value != expected.value || found.quoted != expected.quoted {
			t.Errorf("%s: got %q (%q, quoted=%v), want %q (%q, quoted=%v)",
				pointer, raw, found.value, found.quoted, expected.raw, expected.value, expected.quoted)
		}
	}

	root, err := scalarsByPointer([]byte(`"alone"`))
	if err != nil || root[""].value != "alone" {
		t.Errorf("a bare string is its own root: %v, %v", root, err)
	}
	for _, invalid := range []string{"", "{", `{"a":}`, "404 Not Found", `{"a":1} trailing`} {
		if _, err := scalarsByPointer([]byte(invalid)); err == nil {
			t.Errorf("%q should not be read as JSON", invalid)
		}
	}
}

func TestWithPlaceholdersLeavesEveryOtherByte(t *testing.T) {
	body := []byte(`{ "token":"abc", "count": 42,"again":"abc" }`)
	scalars, err := scalarsByPointer(body)
	if err != nil {
		t.Fatal(err)
	}

	// Out of order on purpose: the replacements are applied by position.
	replaced := withPlaceholders(body, []replacement{
		{scalar: scalars["/again"], variable: "token"},
		{scalar: scalars["/count"], variable: "count"},
		{scalar: scalars["/token"], variable: "token"},
	})
	if want := `{ "token":"{{token}}", "count": {{count}},"again":"{{token}}" }`; string(replaced) != want {
		t.Errorf("got  %s\nwant %s", replaced, want)
	}
	if string(body) != `{ "token":"abc", "count": 42,"again":"abc" }` {
		t.Error("the body itself was changed")
	}
}

func TestTamperKeepsTheEnvelopeAndBreaksTheSeal(t *testing.T) {
	key := make([]byte, 32)
	claims := protocol.SourceCapabilityClaims{
		SpaceID: "toy-space", SourceID: "video-1", Purpose: protocol.PurposePreviewJob,
		IssuedAt: 1_000, ExpiresAt: 1_600, Kind: protocol.KindVideo, Locator: "https://uploads.example.com/clip.mp4",
	}
	sourceID := "video-1"
	options := protocol.VerifyCapabilityOptions{
		SpaceID: "toy-space", ExpectedPurpose: protocol.PurposePreviewJob, Keys: protocol.CapabilityKeyMap{"k1": key},
		Now: 1_100, AllowedSourceOrigins: []protocol.SourceOriginRule{{Origin: "https://uploads.example.com"}},
		ExpectedSourceID: &sourceID, ExpectedKind: protocol.KindVideo,
	}

	// Many capabilities, so both first characters ("A" and anything else) are met.
	for range 200 {
		capability, err := protocol.IssueSourceCapability(claims, "k1", key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := protocol.VerifySourceCapability(capability, options); err != nil {
			t.Fatalf("an untouched capability should verify: %v", err)
		}

		changed, err := tamper(capability)
		if err != nil {
			t.Fatal(err)
		}
		if changed == capability || len(changed) != len(capability) {
			t.Fatalf("tamper should change one character: %q became %q", capability, changed)
		}
		_, err = protocol.VerifySourceCapability(changed, options)
		if code, _ := protocol.CodeOf(err); code != protocol.CodeAuthenticationFailed {
			t.Fatalf("a tampered capability should fail authentication, got %v", err)
		}
	}

	if _, err := tamper("v1.k1.iv"); err == nil {
		t.Error("a capability without four segments cannot be tampered with")
	}
}

func TestDiffShowsWhereBodiesPart(t *testing.T) {
	if diff([]byte("same"), []byte("same")) != "" {
		t.Error("equal bodies have no difference")
	}

	long := strings.Repeat("a", 300)
	got := diff([]byte(long+"X"+long), []byte(long+"Y"+long))
	want := "differs at byte 300 (want 601 bytes, got 601):\n" +
		"want …\"" + strings.Repeat("a", 80) + "X" + strings.Repeat("a", 79) + "\"…\n" +
		"got  …\"" + strings.Repeat("a", 80) + "Y" + strings.Repeat("a", 79) + "\"…"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}

	if got := diff([]byte("abc"), []byte("ab")); !strings.Contains(got, "differs at byte 2 (want 3 bytes, got 2)") {
		t.Errorf("a shorter body differs where it ends: %s", got)
	}
}

func TestTheRecordedScenarioLoads(t *testing.T) {
	scenario, err := Load("testdata/scenario.json")
	if err != nil {
		t.Fatal(err)
	}

	for _, app := range []string{"full", "bare"} {
		if _, ok := scenario.Config.Apps[app]; !ok {
			t.Errorf("the recorded scenario has no %q app", app)
		}
	}
	environment, err := scenario.Config.Environment("full", "postgres://localhost/parity")
	if err != nil || environment[scenario.Config.DatabaseVariable] != "postgres://localhost/parity" {
		t.Errorf("the full app's database URL was not put in: %v, %v", environment[scenario.Config.DatabaseVariable], err)
	}
	if !scenario.Steps[0].At.After(scenario.Config.StartsAt) {
		t.Errorf("the first step is at %s, not after the start %s", scenario.Steps[0].At, scenario.Config.StartsAt)
	}
}

func TestTheRecordedScenarioMintsOnlyWhatThisPackageCanIssue(t *testing.T) {
	// A replay issues each capability under a key its own Control handed out.
	// With a stand-in key, every claim set the scenario mints must be one the
	// Go issuer accepts, or the step that sends it could never be replayed.
	scenario, err := Load("testdata/scenario.json")
	if err != nil {
		t.Fatal(err)
	}

	run := replay{bound: map[string]string{}}
	standIn := protocol.EncodeBase64URL(make([]byte, 32))
	minted := 0
	for _, step := range scenario.Steps {
		for _, mint := range step.Mint {
			for _, name := range variablesIn(mint.Key) {
				run.bound[name] = standIn
			}
			if err := run.mint(mint); err != nil {
				t.Errorf("step %q: capability %s cannot be issued: %v", step.Name, mint.Variable, err)
			}
			minted++
		}
	}
	if minted == 0 {
		t.Error("the recorded scenario mints no capability")
	}
}
