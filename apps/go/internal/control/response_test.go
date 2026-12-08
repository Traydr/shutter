package control

import (
	"fmt"
	"net/http"
	"testing"
)

// Spelled as bytes so the test's source shows what it holds.
const (
	lineSeparator      = "\xe2\x80\xa8"
	paragraphSeparator = "\xe2\x80\xa9"
	backslash          = "\x5c"
)

func TestEncodeJSONWritesWhatJSONStringifyWrites(t *testing.T) {
	// The expected text is JSON.stringify's output for the same value.
	value := struct {
		A string `json:"a"`
		B string `json:"b"`
	}{
		A: "<>&" + lineSeparator + paragraphSeparator + "\x00\b\f\n\r\t\x1f\x7f\"\\é😀",
		B: backslash + "u2028",
	}
	want := "{\"a\":\"<>&" + lineSeparator + paragraphSeparator + "\\u0000\\b\\f\\n\\r\\t\\u001f\x7f\\\"\\\\é😀\",\"b\":\"\\\\u2028\"}"

	encoded, err := EncodeJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != want {
		t.Errorf("encoded %q, want %q", encoded, want)
	}
}

func TestProblemsMatchTheNodeService(t *testing.T) {
	// Each body is problemResponse's output for the same arguments.
	cases := []struct {
		code      ProblemCode
		requestID string
		detail    string
		status    int
		body      string
	}{
		{ProblemUnauthorized, "rid", "", 401,
			`{"type":"https://shutter.traydr.dev/problems/unauthorized","title":"Unauthorized","status":401,"code":"unauthorized","requestId":"rid"}`},
		{ProblemNotFound, "rid", "", 404,
			`{"type":"https://shutter.traydr.dev/problems/not_found","title":"Not Found","status":404,"code":"not_found","requestId":"rid"}`},
		{ProblemRequestInvalid, "rid", "qualities must not be empty", 400,
			`{"type":"https://shutter.traydr.dev/problems/request_invalid","title":"Bad Request","status":400,"code":"request_invalid","detail":"qualities must not be empty","requestId":"rid"}`},
		{ProblemServiceUnavailable, "", "", 503,
			`{"type":"https://shutter.traydr.dev/problems/service_unavailable","title":"Service Unavailable","status":503,"code":"service_unavailable"}`},
		{ProblemConfigurationError, "rid", "", 503,
			`{"type":"https://shutter.traydr.dev/problems/configuration_error","title":"Service Unavailable","status":503,"code":"configuration_error","requestId":"rid"}`},
		{ProblemInternalInvariant, "rid", "", 409,
			`{"type":"https://shutter.traydr.dev/problems/internal_invariant","title":"Conflict","status":409,"code":"internal_invariant","requestId":"rid"}`},
		{ProblemConflict, "rid", "the Space already exists", 409,
			`{"type":"https://shutter.traydr.dev/problems/conflict","title":"Conflict","status":409,"code":"conflict","detail":"the Space already exists","requestId":"rid"}`},
		{ProblemPayloadTooLarge, "rid", "", 413,
			`{"type":"https://shutter.traydr.dev/problems/payload_too_large","title":"Content Too Large","status":413,"code":"payload_too_large","requestId":"rid"}`},
	}

	for _, vector := range cases {
		response := Problem(vector.code, vector.requestID, vector.detail)
		if response.Status != vector.status || string(response.Body) != vector.body {
			t.Errorf("%s: status %d, body %s", vector.code, response.Status, response.Body)
		}
		if response.Status != vector.code.Status() {
			t.Errorf("%s: Status() is %d", vector.code, vector.code.Status())
		}
		if response.Header.Get("Content-Type") != "application/problem+json" || response.Header.Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s: headers %v", vector.code, response.Header)
		}

		challenge := response.Header.Get("Www-Authenticate")
		if (vector.code == ProblemUnauthorized) != (challenge == "Bearer") {
			t.Errorf("%s: challenge %q", vector.code, challenge)
		}
	}

	if unknown := Problem("made_up", "rid", ""); unknown.fault == nil {
		t.Error("an unknown problem code built a response")
	}
}

func TestFailureFamily(t *testing.T) {
	failure := Failure(http.StatusConflict, "stale_attempt")
	if failure.Status != 409 || string(failure.Body) != `{"error":{"code":"stale_attempt"}}` {
		t.Errorf("status %d, body %s", failure.Status, failure.Body)
	}
	if failure.Header.Get("Content-Type") != "application/json" || failure.Header.Get("Cache-Control") != "private, no-store" {
		t.Errorf("headers %v", failure.Header)
	}
	if failure.Header.Get("Www-Authenticate") != "" {
		t.Error("a plain failure carries a challenge")
	}

	unauthorized := Unauthorized()
	if unauthorized.Status != 401 || string(unauthorized.Body) != `{"error":{"code":"unauthorized"}}` || unauthorized.Header.Get("Www-Authenticate") != "Bearer" {
		t.Errorf("unauthorized: %d %s %v", unauthorized.Status, unauthorized.Body, unauthorized.Header)
	}
}

func TestWithDoesNotChangeTheResponseItWasCalledOn(t *testing.T) {
	base := JSON(http.StatusOK, map[string]int{"a": 1})
	marked := base.NoStore()

	if base.Header.Get("Cache-Control") != "" {
		t.Error("NoStore changed the original response's headers")
	}
	if marked.Header.Get("Cache-Control") != "private, no-store" || marked.Header.Get("Content-Type") != "application/json" {
		t.Errorf("headers %v", marked.Header)
	}
}

func TestErrorTypeNamesTheTypeNeverTheMessage(t *testing.T) {
	if name := ErrorType(&EnvError{Variables: []string{"sentinel"}}); name != "control.EnvError" {
		t.Errorf("named %q", name)
	}
	if name := ErrorType(ErrBodyInvalid); name != "errors.errorString" {
		t.Errorf("named %q", name)
	}
	if name := ErrorType(fmt.Errorf("read the registry: %w", fmt.Errorf("query: %w", &EnvError{}))); name != "control.EnvError" {
		t.Errorf("a wrapped error was named %q", name)
	}
	if name := ErrorType(fmt.Errorf("sentinel %d", 1)); name != "fmt.wrapError" && name != "errors.errorString" {
		t.Errorf("a formatted error was named %q", name)
	}
	if name := ErrorType(nil); name != "Error" {
		t.Errorf("named %q", name)
	}
	if name := ErrorType(genericError[map[string]int]{}); name != "Error" {
		t.Errorf("a type name that does not fit an event field was reported as %q", name)
	}
}

type genericError[T any] struct{}

func (genericError[T]) Error() string { return "sentinel" }
