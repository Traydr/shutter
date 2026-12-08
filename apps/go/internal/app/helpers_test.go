package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"shutter/internal/control"
	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

// token is a service token long enough to authorize.
var token = strings.Repeat("t", 40)

// fullEnvironment enables every feature.
var fullEnvironment = map[string]string{
	"DATABASE_URL":                 "postgres://shutter:secret@localhost:5432/shutter",
	"SHUTTER_ENCRYPTION_KEY":       strings.Repeat("a", 64),
	"EDGE_CONFIG_TOKEN":            token,
	"ADMIN_API_TOKEN":              token,
	"S3_ENDPOINT":                  "https://account.r2.cloudflarestorage.com",
	"S3_BUCKET":                    "shutter-media",
	"S3_ACCESS_KEY_ID":             "access",
	"S3_SECRET_ACCESS_KEY":         "secret",
	"CLOUDFLARE_ZONE_ID":           "zone",
	"CLOUDFLARE_CACHE_PURGE_TOKEN": token,
	"EDGE_BASE_URL":                "https://edge.example.test",
	"ORIGIN_AUTH_TOKEN":            token,
	"IMGPROXY_BASE_URL":            "http://imgproxy.internal:8080",
	"IMGPROXY_KEY":                 "736563726574",
	"IMGPROXY_SALT":                "68656c6c6f",
	"IMGPROXY_SECRET":              token,
	"VIDEO_EXECUTOR_BASE_URL":      "http://video.internal:3000",
	"VIDEO_EXECUTOR_TOKEN":         token,
	"PDF_EXECUTOR_BASE_URL":        "http://pdf.internal:3000",
	"PDF_EXECUTOR_TOKEN":           token,
}

// without is the full environment with some variables unset.
func without(names ...string) map[string]string {
	return with(nil, names...)
}

// with is the full environment with some variables replaced and some unset.
func with(replaced map[string]string, unset ...string) map[string]string {
	environment := map[string]string{}
	for name, value := range fullEnvironment {
		environment[name] = value
	}
	for name, value := range replaced {
		environment[name] = value
	}
	for _, name := range unset {
		delete(environment, name)
	}

	return environment
}

func lookupIn(environment map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, set := environment[name]

		return value, set
	}
}

func loadEnv(t *testing.T, environment map[string]string) control.Env {
	t.Helper()

	env, err := control.LoadEnv(lookupIn(environment))
	if err != nil {
		t.Fatalf("load the environment: %v", err)
	}

	return env
}

// emitted is one event a recordingLogger received.
type emitted struct {
	level telemetry.Level
	event protocol.Event
}

// recordingLogger keeps every event, as the service's logger would receive it.
type recordingLogger struct {
	mutex  sync.Mutex
	events []emitted
}

func (logger *recordingLogger) Emit(level telemetry.Level, event protocol.Event) {
	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	logger.events = append(logger.events, emitted{level, event})
}

func (logger *recordingLogger) Shutdown(context.Context) error { return nil }

func (logger *recordingLogger) all() []emitted {
	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	return append([]emitted(nil), logger.events...)
}

// named returns the events with the name, oldest first.
func (logger *recordingLogger) named(name string) []emitted {
	matching := []emitted{}
	for _, entry := range logger.all() {
		if entry.event.Event == name {
			matching = append(matching, entry)
		}
	}

	return matching
}

// eventually polls until check passes, and fails the test after two seconds.
func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// build resolves an environment into a runtime that is closed with the test.
func build(t *testing.T, environment map[string]string, deps Dependencies) *Runtime {
	t.Helper()

	if deps.Logger == nil {
		deps.Logger = &recordingLogger{}
	}
	runtime, err := Build(loadEnv(t, environment), deps)
	if err != nil {
		t.Fatalf("build the runtime: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })

	return runtime
}

// exchange is one request to a handler.
type exchange struct {
	method  string
	path    string
	headers map[string]string
	body    string
}

// answer is what a handler answered.
type answer struct {
	status int
	header http.Header
	body   string
}

func send(t *testing.T, handler http.Handler, call exchange) answer {
	t.Helper()

	method := call.method
	if method == "" {
		method = http.MethodGet
	}
	var body io.Reader
	if call.body != "" {
		body = strings.NewReader(call.body)
	}
	request := httptest.NewRequest(method, "http://shutter.test"+call.path, body)
	for name, value := range call.headers {
		request.Header.Set(name, value)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	return answer{status: recorder.Code, header: recorder.Header(), body: recorder.Body.String()}
}

func bearer(value string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + value}
}

func jsonRequest(value string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + value, "Content-Type": "application/json"}
}

// unregistered reports the answer of a request no route serves. While a route
// package is still a stub, its routes answer this way.
func (response answer) unregistered() bool {
	return response.status == http.StatusNotFound && strings.HasPrefix(response.header.Get("Content-Type"), "text/plain")
}
