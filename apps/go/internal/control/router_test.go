package control

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

const serviceToken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

var errNamed = errors.New("a fault the group names")

// newTestRouter registers routes of every kind Control has, each echoing what
// the router handed it. Its shape mirrors the app the expectations were
// observed on: static routes, a GET and PUT on one template, POST-only
// routes, and an admin group behind a guard, a body limit, and a fallback.
func newTestRouter(logger telemetry.Logger) *Router {
	router := NewRouter(logger)
	RegisterStatic(router)

	echo := func(request *Request) (Response, error) {
		return JSON(http.StatusOK, map[string]string{
			"spaceId":  request.Param("spaceId"),
			"sourceId": request.Param("sourceId"),
			"kind":     request.Param("kind"),
			"pathname": request.Pathname,
		}), nil
	}
	router.Handle(http.MethodGet, protocol.RoutePreviewJob, echo)
	router.Handle(http.MethodPut, protocol.RoutePreviewJob, func(request *Request) (Response, error) {
		body, err := request.JSON()
		if err != nil {
			return Failure(http.StatusBadRequest, "request_invalid"), nil
		}

		return JSON(http.StatusAccepted, map[string]any{"keys": body.Keys}).
			With("Location", request.Pathname).With("Retry-After", "5"), nil
	})
	router.Handle(http.MethodPost, protocol.RouteSourcePurge, echo)
	router.Handle(http.MethodPost, protocol.RouteExecutorClaim, func(request *Request) (Response, error) {
		switch request.Param("kind") {
		case "boom":
			return Response{}, errors.New("sentinel-secret-error-message")
		case "panic":
			panic("sentinel-secret-panic-message")
		case "empty":
			return NoContent(), nil
		case "pdf":
			request.SetPreviewKind(protocol.KindPDF)
		}

		return JSON(http.StatusOK, map[string]string{"kind": request.Param("kind")}), nil
	})
	router.All(protocol.RouteExecutorFail, func(*Request) (Response, error) {
		return Failure(http.StatusServiceUnavailable, "service_unavailable"), nil
	})

	admin := router.Group("/v1/admin")
	admin.Guard(func(request *Request) (Response, bool) {
		if !request.BearerMatches(serviceToken) {
			return request.Problem(ProblemUnauthorized), true
		}

		return Response{}, false
	})
	admin.LimitBody(16, func(request *Request) Response { return request.Problem(ProblemPayloadTooLarge) })
	admin.OnError(func(request *Request, err error) (Response, bool) {
		switch {
		case IsBodyError(err):
			return request.ProblemDetail(ProblemRequestInvalid, err.Error()), true
		case errors.Is(err, errNamed):
			return request.ProblemDetail(ProblemConflict, "the Space already exists"), true
		}

		return Response{}, false
	})
	admin.Handle(http.MethodGet, protocol.RouteAdminOverview, func(*Request) (Response, error) {
		return JSON(http.StatusOK, map[string]bool{"overview": true}).NoStore(), nil
	})
	admin.Handle(http.MethodPost, protocol.RouteAdminSpaces, func(request *Request) (Response, error) {
		body, err := request.JSON()
		if err != nil {
			return Response{}, err
		}
		switch body.Field("id").Text {
		case "taken":
			return Response{}, errNamed
		case "fault":
			return Response{}, errors.New("sentinel-secret-error-message")
		}

		return JSON(http.StatusCreated, map[string]any{"keys": body.Keys}).NoStore(), nil
	})
	admin.Handle(http.MethodGet, protocol.RouteAdminSpace, func(request *Request) (Response, error) {
		return JSON(http.StatusOK, map[string]string{"spaceId": request.Param("spaceId")}).NoStore(), nil
	})
	admin.Fallback(func(request *Request) (Response, error) {
		return request.Problem(ProblemNotFound), nil
	})

	return router
}

func serve(t *testing.T) (*httptest.Server, *recordingLogger) {
	t.Helper()

	logger := &recordingLogger{}

	return startServer(t, newTestRouter(logger)), logger
}

// startServer serves a router the way Control's process does.
func startServer(t *testing.T, router *Router) *httptest.Server {
	t.Helper()

	server := httptest.NewUnstartedServer(router)
	server.Config = NewServer(router, 0)
	server.Start()
	t.Cleanup(server.Close)

	return server
}

const (
	plain404 = "404 Not Found"
	admin    = "Authorization: Bearer " + serviceToken
	asJSON   = "Content-Type: application/json"
)

// Each case is a request line the Node service was sent, with the status, the
// logged route template, and the body it answered.
func TestRoutingMatchesTheNodeService(t *testing.T) {
	const job = protocol.RoutePreviewJob
	const unmatched = protocol.UnmatchedRoute

	cases := []struct {
		name    string
		request string
		status  int
		route   string
		body    string
	}{
		{"static route", bare("GET", "/healthz"), 200, "", `{"ok":true,"service":"control"}`},
		{"query is ignored", bare("GET", "/healthz?a=b"), 200, "", `{"ok":true,"service":"control"}`},
		{"fragment is ignored", bare("GET", "/healthz#frag"), 200, "", `{"ok":true,"service":"control"}`},
		{"absolute-form target", bare("GET", "http://other.example/healthz"), 200, "", `{"ok":true,"service":"control"}`},
		{"encoded literal segment", bare("GET", "/%68ealthz"), 200, "", `{"ok":true,"service":"control"}`},
		{"trailing slash", bare("GET", "/healthz/"), 404, unmatched, plain404},
		{"wrong method on a static route", withBody("POST", "/healthz", ""), 404, unmatched, plain404},
		{"unknown path", bare("GET", "/nothing"), 404, unmatched, plain404},
		{"root", bare("GET", "/"), 404, unmatched, plain404},
		{"leading double slash", bare("GET", "//healthz"), 404, unmatched, plain404},
		{"OPTIONS", bare("OPTIONS", "/healthz"), 404, unmatched, plain404},
		{"PATCH", withBody("PATCH", "/healthz", ""), 404, unmatched, plain404},
		{"favicon is not a logged template", bare("GET", "/favicon.svg"), 200, unmatched, string(faviconSVG)},

		{"parameters", bare("GET", "/v1/spaces/sp/sources/src/previews/video"), 200, job,
			`{"kind":"video","pathname":"/v1/spaces/sp/sources/src/previews/video","sourceId":"src","spaceId":"sp"}`},
		{"encoded slash stays in its parameter", bare("GET", "/v1/spaces/sp/sources/a%2Fb%2fc/previews/video"), 200, job,
			`{"kind":"video","pathname":"/v1/spaces/sp/sources/a%2Fb%2fc/previews/video","sourceId":"a/b/c","spaceId":"sp"}`},
		{"escapes decode in every parameter", bare("GET", "/v1/spaces/s%20p/sources/%C3%A9%e2%82%ac/previews/vid%65o"), 200, job,
			`{"kind":"video","pathname":"/v1/spaces/s%20p/sources/%C3%A9%e2%82%ac/previews/vid%65o","sourceId":"é€","spaceId":"s p"}`},
		{"an encoded percent decodes once", bare("GET", "/v1/spaces/sp/sources/a%252Fb/previews/video"), 200, job,
			`{"kind":"video","pathname":"/v1/spaces/sp/sources/a%252Fb/previews/video","sourceId":"a%2Fb","spaceId":"sp"}`},
		{"invalid UTF-8 stays as written", bare("GET", "/v1/spaces/s%2Fp/sources/a%ffb%2Fc/previews/video"), 200, job,
			`{"kind":"video","pathname":"/v1/spaces/s%2Fp/sources/a%ffb%2Fc/previews/video","sourceId":"a%ffb/c","spaceId":"s/p"}`},
		{"plus is not a space", bare("GET", "/v1/spaces/sp/sources/a+b/previews/video"), 200, job,
			`{"kind":"video","pathname":"/v1/spaces/sp/sources/a+b/previews/video","sourceId":"a+b","spaceId":"sp"}`},
		{"matrix parameters are part of the segment", bare("GET", "/v1/spaces/sp;x=1/sources/src/previews/video"), 200, job,
			`{"kind":"video","pathname":"/v1/spaces/sp;x=1/sources/src/previews/video","sourceId":"src","spaceId":"sp;x=1"}`},
		{"three dots are a value", bare("GET", "/v1/spaces/sp/sources/.../previews/video"), 200, job,
			`{"kind":"video","pathname":"/v1/spaces/sp/sources/.../previews/video","sourceId":"...","spaceId":"sp"}`},
		{"dot-dot is resolved before routing", bare("GET", "/v1/spaces/a/../a/sources/src/previews/video"), 200, job,
			`{"kind":"video","pathname":"/v1/spaces/a/sources/src/previews/video","sourceId":"src","spaceId":"a"}`},
		{"query after parameters", bare("GET", "/v1/spaces/sp/sources/src/previews/video?x=%2F#frag"), 200, job,
			`{"kind":"video","pathname":"/v1/spaces/sp/sources/src/previews/video","sourceId":"src","spaceId":"sp"}`},
		{"empty segment", bare("GET", "/v1/spaces//sources/src/previews/video"), 404, unmatched, plain404},
		{"dot segment", bare("GET", "/v1/spaces/./sources/src/previews/video"), 404, unmatched, plain404},
		{"encoded dot segment", bare("GET", "/v1/spaces/%2e/sources/src/previews/video"), 404, unmatched, plain404},
		{"encoded dot-dot segment", bare("GET", "/v1/spaces/%2e%2e/sources/src/previews/video"), 404, unmatched, plain404},
		{"trailing slash after parameters", bare("GET", "/v1/spaces/sp/sources/src/previews/video/"), 404, unmatched, plain404},
		{"wrong method on a template", bare("DELETE", "/v1/spaces/sp/sources/src/previews/video"), 404, unmatched, plain404},

		{"JSON response", withBody("POST", "/internal/v1/executors/video/claim", ""), 200, protocol.RouteExecutorClaim, `{"kind":"video"}`},
		{"bare 204", withBody("POST", "/internal/v1/executors/empty/claim", ""), 204, protocol.RouteExecutorClaim, ""},
		{"route for every method", bare("DELETE", "/internal/v1/executors/video/jobs/sp/src/fail"), 503, protocol.RouteExecutorFail,
			`{"error":{"code":"service_unavailable"}}`},

		{"admin guard on a route", bare("GET", "/v1/admin/overview"), 401, protocol.RouteAdminOverview, ""},
		{"admin route", bare("GET", "/v1/admin/overview", admin), 200, protocol.RouteAdminOverview, `{"overview":true}`},
		{"admin encoded literal", bare("GET", "/v1/%61dmin/overview", admin), 200, protocol.RouteAdminOverview, `{"overview":true}`},
		{"admin parameter", bare("GET", "/v1/admin/spaces/a%2Fb", admin), 200, protocol.RouteAdminSpace, `{"spaceId":"a/b"}`},
		{"admin guard on an unknown path", bare("GET", "/v1/admin/nothing"), 401, unmatched, ""},
		{"admin unknown path", bare("GET", "/v1/admin/nothing", admin), 404, unmatched, ""},
		{"admin bare prefix", bare("GET", "/v1/admin", admin), 404, unmatched, ""},
		{"admin bare prefix is guarded", bare("GET", "/v1/admin"), 401, unmatched, ""},
		{"admin prefix with slash", bare("GET", "/v1/admin/", admin), 404, unmatched, ""},
		{"admin deep path, any method", bare("DELETE", "/v1/admin/a/b/c/d", admin), 404, unmatched, ""},
		{"admin wrong method", bare("GET", "/v1/admin/spaces", admin), 404, unmatched, ""},
		{"admin trailing slash", bare("GET", "/v1/admin/overview/", admin), 404, unmatched, ""},
		{"not under the admin prefix", bare("GET", "/v1/adminx", admin), 404, unmatched, plain404},
		{"encoded slash does not enter the admin prefix", bare("GET", "/v1/admin%2Foverview", admin), 404, unmatched, plain404},
		{"dot-dot leaves the admin prefix", bare("GET", "/v1/admin/../healthz"), 404, unmatched, plain404},
	}

	for _, vector := range cases {
		t.Run(vector.name, func(t *testing.T) {
			server, logger := serve(t)

			response := exchange(t, server, vector.request)
			if response.status != vector.status {
				t.Fatalf("status %d, want %d (body %q)", response.status, vector.status, response.body)
			}
			if vector.body != "" && response.body != vector.body {
				t.Errorf("body %q, want %q", response.body, vector.body)
			}

			if vector.route == "" {
				if events := logger.all(); len(events) != 0 {
					t.Errorf("the health check logged %d events", len(events))
				}

				return
			}
			if route := logger.last(t, "control.http.completed").event.HTTPRoute; route != vector.route {
				t.Errorf("logged route %q, want %q", route, vector.route)
			}
		})
	}
}

func TestRequestsTheNodeServiceRefusedGetABare400(t *testing.T) {
	for name, request := range map[string]string{
		"backslash in the path":       bare("GET", "/v1/spaces/sp\\x/sources/src/previews/video"),
		"asterisk target":             bare("OPTIONS", "*"),
		"byte outside ASCII":          bare("GET", "/v1/spaces/sp/sources/caf\xe9/previews/video"),
		"malformed escape (net/http)": bare("GET", "/v1/spaces/sp/sources/a%zzb/previews/video"),
		"method Node does not know":   bare("FOOBAR", "/healthz"),
		"lowercase method":            bare("get", "/healthz"),
	} {
		t.Run(name, func(t *testing.T) {
			server, logger := serve(t)

			response := exchange(t, server, request)
			if response.status != http.StatusBadRequest {
				t.Fatalf("status %d", response.status)
			}
			if events := logger.all(); len(events) != 0 {
				t.Errorf("a refused request line logged %d events", len(events))
			}
		})
	}
}

func TestHeadIsServedAsGetWithoutABody(t *testing.T) {
	server, logger := serve(t)

	response := exchange(t, server, bare("HEAD", "/v1/spaces/sp/sources/src/previews/video"))
	if response.status != http.StatusOK || response.body != "" {
		t.Fatalf("status %d, body %q", response.status, response.body)
	}
	if contentType := response.header.Get("Content-Type"); contentType != "application/json" {
		t.Errorf("content type %q", contentType)
	}

	completed := logger.last(t, "control.http.completed").event
	if completed.HTTPMethod != "HEAD" || completed.HTTPRoute != protocol.RoutePreviewJob {
		t.Errorf("logged %s %s", completed.HTTPMethod, completed.HTTPRoute)
	}

	// HEAD is GET only: a route that serves POST alone has no HEAD.
	if postOnly := exchange(t, server, bare("HEAD", "/v1/spaces/sp/sources/src/purge")); postOnly.status != http.StatusNotFound {
		t.Errorf("HEAD on a POST route answered %d", postOnly.status)
	}

	favicon := exchange(t, server, bare("HEAD", "/favicon.svg"))
	if favicon.status != http.StatusOK || favicon.body != "" {
		t.Errorf("HEAD favicon: status %d, body %q", favicon.status, favicon.body)
	}
}

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestEveryResponseCarriesAServerIssuedRequestID(t *testing.T) {
	server, logger := serve(t)

	seen := map[string]bool{}
	for _, request := range []string{
		bare("GET", "/healthz", "X-Request-Id: caller-controlled-secret"),
		bare("GET", "/nothing", "X-Request-Id: caller-controlled-secret"),
		bare("GET", "/v1/admin/overview", "X-Request-Id: caller-controlled-secret"),
		withBody("POST", "/internal/v1/executors/empty/claim", ""),
		withBody("POST", "/internal/v1/executors/boom/claim", ""),
	} {
		id := exchange(t, server, request).header.Get("X-Request-Id")
		if !uuidV4.MatchString(id) {
			t.Errorf("request ID %q is not a version 4 UUID", id)
		}
		if seen[id] {
			t.Errorf("request ID %q was issued twice", id)
		}
		seen[id] = true
	}

	// The same ID names the request in its event and in a problem body.
	response := exchange(t, server, bare("GET", "/v1/admin/nothing", admin))
	id := response.header.Get("X-Request-Id")
	if logged := logger.last(t, "control.http.completed").event.RequestID; logged != id {
		t.Errorf("event names request %q, response %q", logged, id)
	}
	if !strings.Contains(response.body, `"requestId":"`+id+`"`) {
		t.Errorf("problem body %q does not carry request ID %q", response.body, id)
	}
}

func TestCompletionEventRecordsTheRequestOnce(t *testing.T) {
	server, logger := serve(t)

	exchange(t, server, withBody("POST", "/internal/v1/executors/pdf/claim?token=secret", ""))
	events := logger.all()
	if len(events) != 1 {
		t.Fatalf("%d events for one request", len(events))
	}

	completed := events[0]
	if completed.level != telemetry.Info {
		t.Errorf("level %q", completed.level)
	}
	event := completed.event
	if event.DurationMs == nil || *event.DurationMs < 0 {
		t.Fatalf("duration %v", event.DurationMs)
	}
	event.DurationMs = nil
	if !uuidV4.MatchString(event.RequestID) {
		t.Errorf("request ID %q", event.RequestID)
	}
	event.RequestID = ""
	want := protocol.Event{
		Event:          "control.http.completed",
		HTTPMethod:     "POST",
		HTTPRoute:      protocol.RouteExecutorClaim,
		HTTPStatusCode: 200,
		Outcome:        "ready",
		Kind:           "pdf",
	}
	if event != want {
		t.Errorf("event %+v, want %+v", event, want)
	}

	// A client error is a failed request at info level; a server error is logged as an error.
	exchange(t, server, bare("GET", "/nothing"))
	notFound := logger.last(t, "control.http.completed")
	if notFound.level != telemetry.Info || notFound.event.Outcome != "failed" || notFound.event.HTTPStatusCode != 404 {
		t.Errorf("404 logged as %+v", notFound)
	}
	exchange(t, server, bare("GET", "/internal/v1/executors/video/jobs/sp/src/fail"))
	unavailable := logger.last(t, "control.http.completed")
	if unavailable.level != telemetry.Error || unavailable.event.Outcome != "failed" || unavailable.event.HTTPStatusCode != 503 {
		t.Errorf("503 logged as %+v", unavailable)
	}
}

func TestFaultsAreContainedBehindAGenericBody(t *testing.T) {
	for kind, errorType := range map[string]string{"boom": "errors.errorString", "panic": ErrorTypePanic} {
		t.Run(kind, func(t *testing.T) {
			server, logger := serve(t)

			response := exchange(t, server, withBody("POST", "/internal/v1/executors/"+kind+"/claim", ""))
			if response.status != http.StatusInternalServerError || response.body != `{"error":{"code":"internal_error"}}` {
				t.Fatalf("status %d, body %q", response.status, response.body)
			}
			if response.header.Get("Cache-Control") != "private, no-store" || response.header.Get("Content-Type") != "application/json" {
				t.Errorf("headers %v", response.header)
			}

			failed := logger.last(t, "control.service.failed")
			want := protocol.Event{
				Event:     "control.service.failed",
				RequestID: response.header.Get("X-Request-Id"),
				HTTPRoute: protocol.RouteExecutorClaim,
				Outcome:   "failed",
				ErrorType: errorType,
			}
			if failed.level != telemetry.Error || failed.event != want {
				t.Errorf("event %+v at %q, want %+v", failed.event, failed.level, want)
			}
			if completed := logger.last(t, "control.http.completed"); completed.level != telemetry.Error || completed.event.HTTPStatusCode != 500 {
				t.Errorf("completion %+v", completed)
			}
			for _, logged := range logger.all() {
				if strings.Contains(logged.event.ErrorType, "sentinel") {
					t.Errorf("an event carries the fault's message: %+v", logged.event)
				}
			}
		})
	}
}

func TestResponseHeadersMatchTheNodeService(t *testing.T) {
	server, _ := serve(t)

	cases := []struct {
		name    string
		request string
		header  map[string]string
	}{
		{"JSON", bare("GET", "/healthz"), map[string]string{"Content-Type": "application/json", "Cache-Control": "", "Content-Length": "31"}},
		{"unmatched", bare("GET", "/nothing"), map[string]string{"Content-Type": "text/plain; charset=UTF-8", "Cache-Control": ""}},
		{"bare 204", withBody("POST", "/internal/v1/executors/empty/claim", ""), map[string]string{"Content-Type": "", "Cache-Control": ""}},
		{"failure", bare("GET", "/internal/v1/executors/video/jobs/sp/src/fail"),
			map[string]string{"Content-Type": "application/json", "Cache-Control": "private, no-store", "Www-Authenticate": ""}},
		{"unauthorized problem", bare("GET", "/v1/admin/overview"),
			map[string]string{"Content-Type": "application/problem+json", "Cache-Control": "private, no-store", "Www-Authenticate": "Bearer"}},
		{"problem", bare("GET", "/v1/admin/nothing", admin),
			map[string]string{"Content-Type": "application/problem+json", "Cache-Control": "private, no-store", "Www-Authenticate": ""}},
		{"accepted job", withBody("PUT", "/v1/spaces/sp/sources/a%2fb%41%7e/previews/video", "{}", asJSON),
			map[string]string{"Content-Type": "application/json", "Location": "/v1/spaces/sp/sources/a%2fb%41%7e/previews/video", "Retry-After": "5", "Cache-Control": ""}},
		{"favicon", bare("GET", "/favicon.ico"),
			map[string]string{"Content-Type": "image/x-icon", "Cache-Control": "public, max-age=86400", "X-Content-Type-Options": "nosniff"}},
	}

	for _, vector := range cases {
		t.Run(vector.name, func(t *testing.T) {
			response := exchange(t, server, vector.request)
			for name, want := range vector.header {
				if got := response.header.Get(name); got != want {
					t.Errorf("%s is %q, want %q", name, got, want)
				}
			}
		})
	}
}

func TestGroupChecksRunInOrder(t *testing.T) {
	server, _ := serve(t)
	over := strings.Repeat(" ", 10) + `{"a":1}`

	cases := []struct {
		name    string
		request string
		status  int
		code    string
	}{
		{"body at the limit", withBody("POST", "/v1/admin/spaces", `{"a":1}         `, admin, asJSON), 201, ""},
		{"body over the limit", withBody("POST", "/v1/admin/spaces", over, admin, asJSON), 413, "payload_too_large"},
		{"the guard answers before the limit", withBody("POST", "/v1/admin/spaces", over, asJSON), 401, "unauthorized"},
		{"the limit answers before the fallback", withBody("POST", "/v1/admin/zzz", over, admin), 413, "payload_too_large"},
		{"the limit covers routes that read no body", withBody("DELETE", "/v1/admin/spaces/abc", over, admin), 413, "payload_too_large"},
		{"a GET body is ignored", withBody("GET", "/v1/admin/overview", over, admin), 200, ""},
		{"undeclared length within the limit", chunked("POST", "/v1/admin/spaces", `{"a":1}`, admin, asJSON), 201, ""},
		{"undeclared length over the limit", chunked("POST", "/v1/admin/spaces", over, admin, asJSON), 413, "payload_too_large"},
		{"undeclared length over the limit, no route", chunked("POST", "/v1/admin/zzz", over, admin), 413, "payload_too_large"},
		{"a named error becomes its problem", withBody("POST", "/v1/admin/spaces", `{"id":"taken"}`, admin, asJSON), 409, "conflict"},
		{"an unnamed error is a fault", withBody("POST", "/v1/admin/spaces", `{"id":"fault"}`, admin, asJSON), 500, "internal_error"},
		{"missing content type", withBody("POST", "/v1/admin/spaces", `{"a":1}`, admin), 400, "request_invalid"},
		{"empty body", withBody("POST", "/v1/admin/spaces", "", admin, asJSON), 400, "request_invalid"},
	}

	for _, vector := range cases {
		t.Run(vector.name, func(t *testing.T) {
			response := exchange(t, server, vector.request)
			if response.status != vector.status {
				t.Fatalf("status %d, want %d (body %q)", response.status, vector.status, response.body)
			}
			if vector.code != "" && !strings.Contains(response.body, `"code":"`+vector.code+`"`) {
				t.Errorf("body %q does not name %q", response.body, vector.code)
			}
			if strings.Contains(response.body, "sentinel") {
				t.Errorf("body %q carries a fault's message", response.body)
			}
		})
	}

	detail := exchange(t, server, withBody("POST", "/v1/admin/spaces", `{"a":1}`, admin))
	if !strings.Contains(detail.body, `"detail":"the request body must be application/json"`) {
		t.Errorf("body %q", detail.body)
	}
	invalid := exchange(t, server, withBody("POST", "/v1/admin/spaces", `{"a":1`, admin, asJSON))
	if !strings.Contains(invalid.body, `"detail":"the request body is not valid JSON"`) {
		t.Errorf("body %q", invalid.body)
	}
}

func TestStreamedResponseIsCopiedAndClosed(t *testing.T) {
	logger := &recordingLogger{}
	router := NewRouter(logger)
	stream := &closeRecorder{Reader: strings.NewReader("RIFF-webp-bytes"), closed: make(chan struct{})}
	router.Handle(http.MethodPost, protocol.RouteOptimize, func(*Request) (Response, error) {
		return Stream(http.StatusOK, http.Header{"Content-Type": {"image/webp"}, "Content-Length": {"15"}}, stream).NoStore(), nil
	})
	server := startServer(t, router)

	response := exchange(t, server, withBody("POST", "/internal/v2/optimize", ""))
	if response.status != http.StatusOK || response.body != "RIFF-webp-bytes" {
		t.Fatalf("status %d, body %q", response.status, response.body)
	}
	if response.header.Get("Content-Type") != "image/webp" || response.header.Get("Content-Length") != "15" || response.header.Get("Cache-Control") != "private, no-store" {
		t.Errorf("headers %v", response.header)
	}
	// The body is flushed as it is copied, so the caller can have all of it
	// before the server gets to closing the stream.
	select {
	case <-stream.closed:
	case <-time.After(5 * time.Second):
		t.Error("the stream was left open")
	}
}

type closeRecorder struct {
	io.Reader
	closed chan struct{}
}

func (recorder *closeRecorder) Close() error {
	close(recorder.closed)

	return nil
}

// A slow upstream must not hide the answer: the status and the first bytes
// reach the caller while the rest of the body is still to come.
func TestStreamedResponseReachesTheCallerAsItArrives(t *testing.T) {
	router := NewRouter(&recordingLogger{})
	upstream, feed := io.Pipe()
	router.Handle(http.MethodPost, protocol.RouteOptimize, func(*Request) (Response, error) {
		return Stream(http.StatusOK, http.Header{"Content-Type": {"image/webp"}}, upstream), nil
	})
	server := httptest.NewServer(router)
	defer server.Close()
	defer func() { _ = feed.Close() }()

	go func() { _, _ = feed.Write([]byte("RIFF")) }()

	// The request is sent from the goroutine as well: when the head is held
	// back, it is the request that never returns.
	first := make([]byte, 4)
	received := make(chan error, 1)
	go func() {
		response, err := http.Post(server.URL+"/internal/v2/optimize", "application/json", strings.NewReader("{}"))
		if err != nil {
			received <- err

			return
		}
		defer func() { _ = response.Body.Close() }()

		_, err = io.ReadFull(response.Body, first)
		received <- err
	}()

	select {
	case err := <-received:
		if err != nil || string(first) != "RIFF" {
			t.Fatalf("read %q: %v", first, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first bytes were held back while the upstream was still open")
	}
}

func TestTheServerKeepsTheNodeServersLimitsAndWritesNoLogOfItsOwn(t *testing.T) {
	server := NewServer(http.NotFoundHandler(), 8080)

	if server.Addr != ":8080" || server.ReadHeaderTimeout != time.Minute || server.ReadTimeout != 5*time.Minute ||
		server.IdleTimeout != 6*time.Second || server.MaxHeaderBytes != 16<<10 || server.WriteTimeout != 0 {
		t.Errorf("limits %+v", server)
	}
	// net/http names the remote address in what it logs; none of it may reach stderr.
	if server.ErrorLog == nil || server.ErrorLog.Writer() != io.Discard {
		t.Error("the server's own log is not discarded")
	}
}
