package optimize_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"shutter/internal/control/optimize"
	"shutter/internal/imgproxy"
	"shutter/internal/protocol"
	"shutter/internal/registry"
	"shutter/internal/telemetry"
)

const privateSource = "https://sources.example.com/private/originals/test.jpg"

func marshal(t *testing.T, value any) string {
	t.Helper()

	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}

	return string(encoded)
}

type object = map[string]any

func optimizeBody(t *testing.T, spaceID string, input object) string {
	t.Helper()

	return marshal(t, object{"spaceId": spaceID, "input": input, "width": 640, "quality": 75})
}

// locatedBody is a located input as the v1 Edge routes send it, for the private fixture Space.
func locatedBody(t *testing.T, sourceURL string) string {
	t.Helper()

	return optimizeBody(t, "example-private", object{"type": "located", "sourceUrl": sourceURL})
}

func masterBody(t *testing.T, sourceID string, kind string) string {
	t.Helper()

	return optimizeBody(t, "example-private", object{"type": "master", "sourceId": sourceID, "kind": kind})
}

// privateApp is the app over a registry that holds the private fixture Space.
func privateApp(t *testing.T, configure func(runtime *optimize.Runtime)) *app {
	t.Helper()

	opened := newStore(t)
	opened.create(t, privatePolicy)

	return newApp(t, func(runtime *optimize.Runtime) {
		runtime.Registry = opened.registry
		if configure != nil {
			configure(runtime)
		}
	})
}

var signedPathPattern = regexp.MustCompile(`^/[A-Za-z0-9_-]{43}/rs:fit:640:0:0/q:75/([A-Za-z0-9_-]+)\.webp$`)

// signedSource is the source URL inside a signed imgproxy path.
func signedSource(t *testing.T, path string) string {
	t.Helper()

	match := signedPathPattern.FindStringSubmatch(path)
	if match == nil {
		t.Fatalf("imgproxy path %q is not a signed width-and-quality request", path)
	}
	source, err := base64.RawURLEncoding.DecodeString(match[1])
	if err != nil {
		t.Fatalf("the source segment is not base64url: %v", err)
	}

	return string(source)
}

func TestRejectsDirectAccessToTheRailwayOrigin(t *testing.T) {
	served := privateApp(t, nil)

	missing := served.send(t, call{path: optimizePath, body: locatedBody(t, privateSource), contentType: "application/json"})
	wrong := served.send(t, call{
		path: optimizePath, body: locatedBody(t, privateSource),
		authorization: "Bearer " + strings.Repeat("b", 32), contentType: "application/json",
	})
	lowercase := served.send(t, call{
		path: optimizePath, body: locatedBody(t, privateSource),
		authorization: "bearer " + originToken, contentType: "application/json",
	})

	for _, response := range []*httptest.ResponseRecorder{missing, wrong, lowercase} {
		expectFailure(t, response, http.StatusUnauthorized, "unauthorized")
		if got := response.Header().Get("Www-Authenticate"); got != "Bearer" {
			t.Fatalf("www-authenticate = %q", got)
		}
	}
	if len(served.imgproxy.seen()) != 0 {
		t.Fatal("an unauthorized request reached imgproxy")
	}
}

func TestAnUnsetOrShortOriginTokenOpensNothing(t *testing.T) {
	for name, token := range map[string]func() string{
		"unset": nil,
		"empty": func() string { return "" },
		"short": func() string { return strings.Repeat("a", 31) },
	} {
		t.Run(name, func(t *testing.T) {
			served := newApp(t, func(runtime *optimize.Runtime) { runtime.OriginAuthToken = token })
			presented := "Bearer "
			if token != nil {
				presented += token()
			}

			for _, path := range []string{optimizePath, resolvePath} {
				response := served.send(t, call{path: path, body: "{}", authorization: presented, contentType: "application/json"})
				expectFailure(t, response, http.StatusUnauthorized, "unauthorized")
			}
		})
	}
}

func TestServesALocatedInputThroughASignedImgproxyRequest(t *testing.T) {
	served := privateApp(t, nil)

	response := served.send(t, authorized(optimizePath, locatedBody(t, privateSource)))

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d (body %s)", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Content-Type"); got != "image/webp" {
		t.Fatalf("content-type = %q", got)
	}
	if got := response.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("cache-control = %q", got)
	}
	if response.Body.String() != "RIFF" {
		t.Fatalf("body = %q", response.Body.String())
	}

	requests := served.imgproxy.seen()
	if len(requests) != 1 {
		t.Fatalf("imgproxy received %d requests", len(requests))
	}
	if source := signedSource(t, requests[0].path); source != privateSource {
		t.Fatalf("imgproxy was asked for %q", source)
	}
	if requests[0].authorization != "Bearer "+imgproxySecret {
		t.Fatalf("imgproxy authorization = %q", requests[0].authorization)
	}

	// The signed path is the one imgproxy.BuildRequest produces for the same
	// optimization, so the route adds nothing of its own to it.
	want, err := imgproxy.BuildRequest(imgproxy.Optimization{SourceURL: privateSource, Width: 640, Quality: 75}, *served.imgproxy.endpoint(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := served.imgproxy.server.URL + requests[0].path; got != want.URL {
		t.Fatalf("imgproxy URL = %s, want %s", got, want.URL)
	}
}

func TestRejectsIncompleteOrMalformedOptimizationRequestsBeforeImgproxy(t *testing.T) {
	served := privateApp(t, nil)

	located := object{"type": "located", "sourceUrl": privateSource}
	cases := map[string]call{
		"a missing input": authorized(optimizePath, marshal(t, object{"spaceId": "example-private", "width": 640, "quality": 75})),
		"a missing Space": authorized(optimizePath, marshal(t, object{"input": object{"type": "located", "sourceUrl": "https://s/x"}, "width": 640, "quality": 75})),
		"an extra field": authorized(optimizePath, marshal(t, object{
			"spaceId": "example-private", "input": located, "width": 640, "quality": 75, "key": "legacy-cache-key",
		})),
		"an extra input field": authorized(optimizePath, optimizeBody(t, "example-private", object{
			"type": "master", "sourceId": "source/one", "kind": "video", "key": "caller",
		})),
		"an unknown input type": authorized(optimizePath, optimizeBody(t, "example-private", object{"type": "callback", "url": "https://x"})),
		"a width of zero":       authorized(optimizePath, marshal(t, object{"spaceId": "example-private", "input": located, "width": 0, "quality": 75})),
		"a quality above 100":   authorized(optimizePath, marshal(t, object{"spaceId": "example-private", "input": located, "width": 640, "quality": 101})),
		"a fractional width":    authorized(optimizePath, marshal(t, object{"spaceId": "example-private", "input": located, "width": 640.5, "quality": 75})),
		"an unknown kind":       authorized(optimizePath, masterBody(t, "source/one", "audio")),
		"an empty reference":    authorized(optimizePath, optimizeBody(t, "example-private", object{"type": "resolved", "resolverId": "media", "reference": []string{}})),
		"the wrong content type": {
			path: optimizePath, body: locatedBody(t, privateSource), authorization: "Bearer " + originToken, contentType: "text/plain",
		},
		"no content type":         {path: optimizePath, body: locatedBody(t, privateSource), authorization: "Bearer " + originToken},
		"an empty body":           authorized(optimizePath, ""),
		"a body that is not JSON": authorized(optimizePath, "{"),
		"a JSON null":             authorized(optimizePath, "null"),
		"a JSON array":            authorized(optimizePath, "[]"),
	}
	for name, request := range cases {
		t.Run(name, func(t *testing.T) {
			expectFailure(t, served.send(t, request), http.StatusBadRequest, "request_invalid")
		})
	}

	if len(served.imgproxy.seen()) != 0 {
		t.Fatal("a refused request reached imgproxy")
	}
}

func TestAcceptsAJSONContentTypeWithParametersAndAByteOrderMark(t *testing.T) {
	served := privateApp(t, nil)

	request := authorized(optimizePath, "\ufeff"+locatedBody(t, privateSource))
	request.contentType = "Application/JSON; charset=utf-8"

	if response := served.send(t, request); response.Code != http.StatusOK {
		t.Fatalf("status = %d (body %s)", response.Code, response.Body.String())
	}
}

func TestRejectsLocatedSourcesOutsideTheSpaceAllowlist(t *testing.T) {
	served := privateApp(t, nil)

	for name, source := range map[string]string{
		"another origin":          "https://evil.example/object.jpg",
		"outside the path prefix": "https://sources.example.com/public/object.jpg",
		"a prefix lookalike":      "https://sources.example.com/privateer/object.jpg",
		"a dot segment escape":    "https://sources.example.com/private/../object.jpg",
		"plain http":              "http://sources.example.com/private/object.jpg",
		"credentials":             "https://user:pass@sources.example.com/private/object.jpg",
		"not a URL":               "sources.example.com/private/object.jpg",
	} {
		t.Run(name, func(t *testing.T) {
			expectFailure(t, served.send(t, authorized(optimizePath, locatedBody(t, source))), http.StatusForbidden, "locator_not_allowed")
		})
	}

	if len(served.imgproxy.seen()) != 0 {
		t.Fatal("a refused locator reached imgproxy")
	}
	if events := served.routeEvents(); len(events) != 0 {
		t.Fatalf("a refused locator logged %+v", events)
	}
}

// The allowlist reads a locator as a URL parser does, trimming and dropping
// control characters; imgproxy would be sent the string as written. The Node
// service signed such a string. Here it is refused as a locator.
func TestALocatedSourceThatIsNotWrittenAsItIsReadIsRefusedRatherThanSigned(t *testing.T) {
	served := privateApp(t, nil)

	for name, source := range map[string]string{
		"a leading space":     " " + privateSource,
		"a tab in the scheme": "ht\ttps://sources.example.com/private/originals/test.jpg",
	} {
		t.Run(name, func(t *testing.T) {
			expectFailure(t, served.send(t, authorized(optimizePath, locatedBody(t, source))), http.StatusForbidden, "locator_not_allowed")
		})
	}

	if len(served.imgproxy.seen()) != 0 {
		t.Fatal("a refused locator reached imgproxy")
	}
	if events := served.routeEvents(); len(events) != 0 {
		t.Fatalf("a refused locator logged %+v", events)
	}
}

func TestPresignsTheStoredMasterForAMasterInput(t *testing.T) {
	masters := mastersAt("https://r2.example.test/signed-master?signature=secret")
	served := privateApp(t, func(runtime *optimize.Runtime) { runtime.MasterStore = masters })

	unauthorized := served.send(t, call{path: optimizePath, body: masterBody(t, "source/one", "video"), contentType: "application/json"})
	expectFailure(t, unauthorized, http.StatusUnauthorized, "unauthorized")

	response := served.send(t, authorized(optimizePath, masterBody(t, "source/one", "video")))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d (body %s)", response.Code, response.Body.String())
	}
	if want := []string{protocol.MasterPreviewKey("example-private", "source/one", protocol.KindVideo)}; !reflect.DeepEqual(masters.asked(), want) {
		t.Fatalf("presigned keys = %v, want %v", masters.asked(), want)
	}

	requests := served.imgproxy.seen()
	if len(requests) != 1 {
		t.Fatalf("imgproxy received %d requests", len(requests))
	}
	if source := signedSource(t, requests[0].path); source != "https://r2.example.test/signed-master?signature=secret" {
		t.Fatalf("imgproxy was asked for %q", source)
	}
}

func TestDoesNotExposeAPresignedMasterURLWhenImgproxyFails(t *testing.T) {
	const signed = "https://r2.example.test/master?X-Amz-Signature=do-not-log"
	served := privateApp(t, func(runtime *optimize.Runtime) { runtime.MasterStore = mastersAt(signed) })
	served.imgproxy.answer(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusBadGateway)
		_, _ = writer.Write([]byte("could not fetch " + signed))
	})

	response := served.send(t, authorized(optimizePath, masterBody(t, "one", "pdf")))

	expectFailure(t, response, http.StatusBadGateway, "optimization_failed")
	logged := ""
	for _, entry := range served.logger.all() {
		logged += marshal(t, entry.event) + "\n"
	}
	if !strings.Contains(logged, "control.optimize.failed") {
		t.Fatalf("the failure was not logged: %s", logged)
	}
	if strings.Contains(logged, "do-not-log") || strings.Contains(logged, "r2.example.test") {
		t.Fatalf("the presigned URL reached the log: %s", logged)
	}
}

func TestAnswers503WhenTheDeploymentCannotServeAndNotFoundForAnUnknownSpace(t *testing.T) {
	opened := newStore(t)
	opened.create(t, privatePolicy)

	noImgproxy := newApp(t, func(runtime *optimize.Runtime) {
		runtime.Registry = opened.registry
		runtime.Imgproxy = nil
	})
	noRegistry := newApp(t, nil)
	noMasterStore := newApp(t, func(runtime *optimize.Runtime) { runtime.Registry = opened.registry })
	registryDown := newApp(t, func(runtime *optimize.Runtime) { runtime.Registry = downRegistry{opened.registry} })

	expectFailure(t, noImgproxy.send(t, authorized(optimizePath, locatedBody(t, privateSource))), http.StatusServiceUnavailable, "service_unavailable")
	expectFailure(t, noRegistry.send(t, authorized(optimizePath, locatedBody(t, privateSource))), http.StatusServiceUnavailable, "service_unavailable")
	expectFailure(t, noMasterStore.send(t, authorized(optimizePath, masterBody(t, "source/one", "video"))), http.StatusServiceUnavailable, "service_unavailable")
	expectFailure(t, registryDown.send(t, authorized(optimizePath, locatedBody(t, privateSource))), http.StatusServiceUnavailable, "service_unavailable")
	expectFailure(t,
		registryDown.send(t, authorized(optimizePath, optimizeBody(t, "example-private", object{"type": "resolved", "resolverId": "media", "reference": []string{"x"}}))),
		http.StatusServiceUnavailable, "service_unavailable",
	)

	missing := optimizeBody(t, "missing", object{"type": "located", "sourceUrl": privateSource})
	expectFailure(t, noMasterStore.send(t, authorized(optimizePath, missing)), http.StatusNotFound, "not_found")

	// A resolved input without a resolver service is unavailable, not unknown.
	resolved := optimizeBody(t, "example-private", object{"type": "resolved", "resolverId": "media", "reference": []string{"x"}})
	expectFailure(t, noMasterStore.send(t, authorized(optimizePath, resolved)), http.StatusServiceUnavailable, "service_unavailable")

	for _, served := range []*app{noImgproxy, noRegistry, noMasterStore, registryDown} {
		if len(served.imgproxy.seen()) != 0 {
			t.Fatal("an unserved request reached imgproxy")
		}
		if events := served.routeEvents(); len(events) != 0 {
			t.Fatalf("an unserved request logged %+v", events)
		}
	}
}

func TestADecommissionedSpaceIsNotServed(t *testing.T) {
	opened := newStore(t)
	opened.create(t, privatePolicy)
	if _, err := opened.registry.DecommissionSpace(context.Background(), privatePolicy.ID); err != nil {
		t.Fatal(err)
	}
	served := newApp(t, func(runtime *optimize.Runtime) { runtime.Registry = opened.registry })

	expectFailure(t, served.send(t, authorized(optimizePath, locatedBody(t, privateSource))), http.StatusNotFound, "not_found")
}

func TestEndsTheImgproxyExchangeWhenTheEdgeDisconnects(t *testing.T) {
	served := privateApp(t, nil)
	abandoned := make(chan struct{})
	served.imgproxy.answer(func(writer http.ResponseWriter, request *http.Request) {
		// net/http holds a response head until it has 512 body bytes to sniff,
		// and sends what follows at once only under a declared length. So the
		// stub declares more than it sends: the Edge holds the first bytes while
		// the rest is still to come.
		writer.Header().Set("Content-Type", "image/webp")
		writer.Header().Set("Content-Length", "4096")
		_, _ = writer.Write(bytes.Repeat([]byte("RIFF"), 512))
		writer.(http.Flusher).Flush()

		<-request.Context().Done()
		close(abandoned)
	})
	front := httptest.NewServer(served.router)
	t.Cleanup(front.Close)

	edge, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	outgoing, err := http.NewRequestWithContext(edge, http.MethodPost, front.URL+optimizePath, strings.NewReader(locatedBody(t, privateSource)))
	if err != nil {
		t.Fatal(err)
	}
	outgoing.Header.Set("Authorization", "Bearer "+originToken)
	outgoing.Header.Set("Content-Type", "application/json")

	response, err := http.DefaultTransport.RoundTrip(outgoing)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	first := make([]byte, 512)
	if _, err := io.ReadFull(response.Body, first); err != nil || !bytes.HasPrefix(first, []byte("RIFFRIFF")) {
		t.Fatalf("first bytes = %q, %v", first[:8], err)
	}

	select {
	case <-abandoned:
		t.Fatal("the imgproxy exchange ended while the Edge was still reading")
	case <-time.After(50 * time.Millisecond):
	}

	disconnect()

	select {
	case <-abandoned:
	case <-time.After(10 * time.Second):
		t.Fatal("the imgproxy exchange outlived the Edge's request")
	}
}

func TestSendsThroughTheConfiguredImgproxyTransport(t *testing.T) {
	var sent atomic.Int32
	var deadline atomic.Bool
	served := privateApp(t, func(runtime *optimize.Runtime) {
		runtime.ImgproxyFetch = func(ctx context.Context, request imgproxy.Request) (*imgproxy.Response, error) {
			sent.Add(1)
			if limit, bounded := ctx.Deadline(); bounded && time.Until(limit) <= imgproxy.RequestTimeout {
				deadline.Store(true)
			}
			if request.Authorization != "Bearer "+imgproxySecret {
				return nil, errors.New("unexpected authorization")
			}

			return &imgproxy.Response{
				Status: http.StatusOK,
				Header: http.Header{"Content-Type": {"image/webp"}},
				Body:   io.NopCloser(strings.NewReader("webp")),
			}, nil
		}
	})

	response := served.send(t, authorized(optimizePath, locatedBody(t, privateSource)))

	if response.Code != http.StatusOK || response.Body.String() != "webp" {
		t.Fatalf("status = %d, body = %q", response.Code, response.Body.String())
	}
	if sent.Load() != 1 || len(served.imgproxy.seen()) != 0 {
		t.Fatalf("the configured transport sent %d requests; the stub saw %d", sent.Load(), len(served.imgproxy.seen()))
	}
	if !deadline.Load() {
		t.Fatal("the exchange was not bounded by the imgproxy request timeout")
	}
}

// closeTracker reports when a body was closed.
type closeTracker struct {
	io.Reader
	closed atomic.Bool
}

func (body *closeTracker) Close() error {
	body.closed.Store(true)

	return nil
}

func TestForwardsImgproxysContentLengthButNotForAnEncodedBody(t *testing.T) {
	t.Run("a sized answer keeps its length", func(t *testing.T) {
		served := privateApp(t, nil)
		served.imgproxy.answer(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "image/webp")
			writer.Header().Set("Content-Length", "4")
			_, _ = writer.Write([]byte("RIFF"))
		})

		sized := served.send(t, authorized(optimizePath, locatedBody(t, privateSource)))
		if sized.Header().Get("Content-Length") != "4" || sized.Body.String() != "RIFF" {
			t.Fatalf("content-length = %q, body = %q", sized.Header().Get("Content-Length"), sized.Body.String())
		}
	})

	t.Run("a chunked answer stays chunked", func(t *testing.T) {
		served := privateApp(t, nil)
		served.imgproxy.answer(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "image/webp")
			_, _ = writer.Write([]byte("RI"))
			writer.(http.Flusher).Flush()
			_, _ = writer.Write([]byte("FF"))
		})

		chunked := served.send(t, authorized(optimizePath, locatedBody(t, privateSource)))
		if _, present := chunked.Header()["Content-Length"]; present || chunked.Body.String() != "RIFF" {
			t.Fatalf("header = %v, body = %q", chunked.Header(), chunked.Body.String())
		}
	})

	t.Run("an encoded answer from a transport that passes one through has no length", func(t *testing.T) {
		body := &closeTracker{Reader: strings.NewReader("RIFF")}
		served := privateApp(t, func(runtime *optimize.Runtime) {
			runtime.ImgproxyFetch = func(context.Context, imgproxy.Request) (*imgproxy.Response, error) {
				return &imgproxy.Response{
					Status: http.StatusOK,
					Header: http.Header{"Content-Type": {"image/webp"}, "Content-Length": {"2"}, "Content-Encoding": {"gzip"}},
					Body:   body,
				}, nil
			}
		})

		decoded := served.send(t, authorized(optimizePath, locatedBody(t, privateSource)))
		if _, present := decoded.Header()["Content-Length"]; present || decoded.Body.String() != "RIFF" {
			t.Fatalf("header = %v, body = %q", decoded.Header(), decoded.Body.String())
		}
		if !body.closed.Load() {
			t.Fatal("the upstream body was left open")
		}
	})

	t.Run("the real transport refuses an encoded answer", func(t *testing.T) {
		served := privateApp(t, nil)
		served.imgproxy.answer(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "image/webp")
			writer.Header().Set("Content-Encoding", "gzip")
			_, _ = writer.Write([]byte("RIFF"))
		})

		expectFailure(t, served.send(t, authorized(optimizePath, locatedBody(t, privateSource))), http.StatusBadGateway, "optimization_failed")
	})
}

func TestAnAnswerWithoutAContentTypeIsServedAsWebP(t *testing.T) {
	served := privateApp(t, func(runtime *optimize.Runtime) {
		runtime.ImgproxyFetch = func(context.Context, imgproxy.Request) (*imgproxy.Response, error) {
			return &imgproxy.Response{
				Status: http.StatusOK,
				Header: http.Header{"Set-Cookie": {"session=1"}, "X-Upstream": {"imgproxy"}, "Cache-Control": {"public, max-age=31536000"}},
				Body:   io.NopCloser(strings.NewReader("RIFF")),
			}, nil
		}
	})

	response := served.send(t, authorized(optimizePath, locatedBody(t, privateSource)))

	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "image/webp" {
		t.Fatalf("status = %d, content-type = %q", response.Code, response.Header().Get("Content-Type"))
	}
	// Only the type, the length, and Control's own cache directive reach the Edge.
	header := response.Header().Clone()
	header.Del("X-Request-Id")
	want := http.Header{"Content-Type": {"image/webp"}, "Cache-Control": {"private, no-store"}}
	if !reflect.DeepEqual(header, want) {
		t.Fatalf("headers = %v, want %v", header, want)
	}
}

func TestEveryImgproxyFailureAnswers502(t *testing.T) {
	failures := map[string]http.HandlerFunc{
		"a server error": func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusInternalServerError) },
		"a not found":    func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNotFound) },
		"a no content":   func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) },
		"a redirect": func(writer http.ResponseWriter, request *http.Request) {
			http.Redirect(writer, request, "/elsewhere", http.StatusFound)
		},
	}
	for name, respond := range failures {
		t.Run(name, func(t *testing.T) {
			served := privateApp(t, nil)
			served.imgproxy.answer(respond)

			expectFailure(t, served.send(t, authorized(optimizePath, locatedBody(t, privateSource))), http.StatusBadGateway, "optimization_failed")
			if requests := served.imgproxy.seen(); len(requests) != 1 {
				t.Fatalf("imgproxy received %d requests; a redirect must not be followed", len(requests))
			}
		})
	}

	t.Run("an unreachable imgproxy", func(t *testing.T) {
		served := privateApp(t, nil)
		served.imgproxy.server.Close()

		expectFailure(t, served.send(t, authorized(optimizePath, locatedBody(t, privateSource))), http.StatusBadGateway, "optimization_failed")
	})

	t.Run("a master that cannot be presigned", func(t *testing.T) {
		served := privateApp(t, func(runtime *optimize.Runtime) {
			runtime.MasterStore = &masterStore{presign: func(string) (string, error) { return "", errors.New("no credentials") }}
		})

		expectFailure(t, served.send(t, authorized(optimizePath, masterBody(t, "source/one", "video"))), http.StatusBadGateway, "optimization_failed")
		if len(served.imgproxy.seen()) != 0 {
			t.Fatal("a failed presign reached imgproxy")
		}
	})

	t.Run("a master location imgproxy must not be asked for", func(t *testing.T) {
		served := privateApp(t, func(runtime *optimize.Runtime) { runtime.MasterStore = mastersAt("http://r2.example.test/master") })

		expectFailure(t, served.send(t, authorized(optimizePath, masterBody(t, "source/one", "video"))), http.StatusBadGateway, "optimization_failed")
		if len(served.imgproxy.seen()) != 0 {
			t.Fatal("a plain-http source reached imgproxy")
		}
	})
}

func TestLogsNothingOfItsOwnForASuccessAndOneFailureEventForAFailure(t *testing.T) {
	served := privateApp(t, func(runtime *optimize.Runtime) { runtime.MasterStore = mastersAt("https://r2.example.test/master") })

	success := served.send(t, authorized(optimizePath, masterBody(t, "source/one", "pdf")))
	if success.Code != http.StatusOK {
		t.Fatalf("status = %d", success.Code)
	}
	if events := served.routeEvents(); len(events) != 0 {
		t.Fatalf("a success logged %+v", events)
	}

	// The request's one completion event names the master's kind.
	completions := served.logger.all()
	if len(completions) != 1 {
		t.Fatalf("a success logged %d events", len(completions))
	}
	completion := completions[0]
	if completion.level != telemetry.Info || completion.event.DurationMs == nil {
		t.Fatalf("completion = %+v", completion)
	}
	completion.event.DurationMs = nil
	wantCompletion := protocol.Event{
		Event:          "control.http.completed",
		RequestID:      success.Header().Get("X-Request-Id"),
		HTTPMethod:     http.MethodPost,
		HTTPRoute:      "/internal/v2/optimize",
		HTTPStatusCode: http.StatusOK,
		Outcome:        "ready",
		Kind:           "pdf",
	}
	if !reflect.DeepEqual(completion.event, wantCompletion) {
		t.Fatalf("completion = %+v, want %+v", completion.event, wantCompletion)
	}

	served.imgproxy.answer(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusInternalServerError) })
	failure := served.send(t, authorized(optimizePath, masterBody(t, "source/one", "video")))
	expectFailure(t, failure, http.StatusBadGateway, "optimization_failed")

	want := []emitted{{
		level: telemetry.Error,
		event: protocol.Event{Event: "control.optimize.failed", Kind: "video", Outcome: "failed", FailureCode: "service_unavailable"},
	}}
	if events := served.routeEvents(); !reflect.DeepEqual(events, want) {
		t.Fatalf("a failure logged %+v, want %+v", events, want)
	}
}

func TestAFailedLocatedOptimizationNamesNoKind(t *testing.T) {
	served := privateApp(t, nil)
	served.imgproxy.answer(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusInternalServerError) })

	expectFailure(t, served.send(t, authorized(optimizePath, locatedBody(t, privateSource))), http.StatusBadGateway, "optimization_failed")

	want := []emitted{{
		level: telemetry.Error,
		event: protocol.Event{Event: "control.optimize.failed", Outcome: "failed", FailureCode: "service_unavailable"},
	}}
	if events := served.routeEvents(); !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %+v, want %+v", events, want)
	}
	for _, entry := range served.logger.all() {
		if strings.Contains(marshal(t, entry.event), "sources.example.com") {
			t.Fatalf("a locator reached the log: %+v", entry.event)
		}
	}
}

// publicApp is the app over a registry that holds the public fixture Space,
// with the recording presigner behind its resolver service. wrap, when set,
// replaces the registry the routes read through.
func publicApp(t *testing.T, wrap func(registry.Registry) registry.Registry) (*app, *presignRecorder) {
	t.Helper()

	opened := newStore(t)
	opened.create(t, publicPolicy, mediaCredential)
	recorder := &presignRecorder{}

	var reading registry.Registry = opened.registry
	if wrap != nil {
		reading = wrap(reading)
	}

	return newApp(t, func(runtime *optimize.Runtime) {
		runtime.Registry = reading
		runtime.Resolvers = resolverService(opened.registry, recorder)
		runtime.MasterStore = &masterStore{presign: func(key string) (string, error) { return "https://masters.example.test/" + key, nil }}
	}), recorder
}

func resolvedBody(t *testing.T, resolverID string, reference ...string) string {
	t.Helper()

	return optimizeBody(t, "example-public", object{"type": "resolved", "resolverId": resolverID, "reference": reference})
}

func resolveBody(t *testing.T, spaceID string, resolverID string, reference ...string) string {
	t.Helper()

	return marshal(t, object{"spaceId": spaceID, "resolverId": resolverID, "reference": reference})
}

func TestOptimizesAResolvedS3InputThroughAPresignedLocatorThatStaysInsideControl(t *testing.T) {
	served, presigned := publicApp(t, nil)

	response := served.send(t, authorized(optimizePath, resolvedBody(t, "media", "file.one")))

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d (body %s)", response.Code, response.Body.String())
	}
	if want := []string{"originals/file.one 10m0s"}; !reflect.DeepEqual(presigned.asked(), want) {
		t.Fatalf("presigned = %v, want %v", presigned.asked(), want)
	}

	requests := served.imgproxy.seen()
	if len(requests) != 1 {
		t.Fatalf("imgproxy received %d requests", len(requests))
	}
	if strings.Contains(requests[0].path, "X-Amz-Signature") {
		t.Fatalf("the signature is readable in the imgproxy path %q", requests[0].path)
	}
	if source := signedSource(t, requests[0].path); source != "https://objects.example.test/example-bucket/originals/file.one?X-Amz-Signature=sealed" {
		t.Fatalf("imgproxy was asked for %q", source)
	}
	if strings.Contains(response.Body.String()+marshal(t, response.Header()), "X-Amz-Signature") {
		t.Fatal("the presigned locator reached the Edge")
	}
}

func TestOptimizesAResolvedTemplateInput(t *testing.T) {
	served, presigned := publicApp(t, nil)

	response := served.send(t, authorized(optimizePath, resolvedBody(t, "ut", "example-project", "file 9")))
	expectFailure(t, response, http.StatusNotFound, "not_found")

	response = served.send(t, authorized(optimizePath, resolvedBody(t, "ut", "example-project", "file_9")))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d (body %s)", response.Code, response.Body.String())
	}
	requests := served.imgproxy.seen()
	if len(requests) != 1 || signedSource(t, requests[0].path) != "https://example-project.ufs.sh/f/file_9" {
		t.Fatalf("imgproxy requests = %+v", requests)
	}
	if len(presigned.asked()) != 0 {
		t.Fatalf("a template presigned %v", presigned.asked())
	}
}

func TestAnswersEachResolutionFailureWithItsOwnStatus(t *testing.T) {
	served, _ := publicApp(t, func(inner registry.Registry) registry.Registry {
		return credentialRegistry{Registry: inner, credential: registry.CredentialRead{Outcome: registry.CredentialAbsent}}
	})
	request := func(input object) *httptest.ResponseRecorder {
		return served.send(t, authorized(optimizePath, optimizeBody(t, "example-public", input)))
	}

	expectFailure(t, request(object{"type": "resolved", "resolverId": "nope", "reference": []string{"x"}}), http.StatusNotFound, "not_found")
	expectFailure(t, request(object{"type": "resolved", "resolverId": "ut", "reference": []string{"other", "x"}}), http.StatusNotFound, "not_found")
	expectFailure(t, request(object{"type": "resolved", "resolverId": "media", "reference": []string{"x"}}), http.StatusServiceUnavailable, "configuration_error")
	expectFailure(t, request(object{"type": "located", "sourceUrl": "https://elsewhere.example/x"}), http.StatusForbidden, "locator_not_allowed")
	expectFailure(t, request(object{"type": "callback", "url": "https://x"}), http.StatusBadRequest, "request_invalid")
	expectFailure(t, served.send(t, call{path: optimizePath, body: "{}", contentType: "application/json"}), http.StatusUnauthorized, "unauthorized")

	expectFailure(t,
		served.send(t, authorized(resolvePath, resolveBody(t, "example-public", "media", "x"))),
		http.StatusServiceUnavailable, "configuration_error",
	)
	expectFailure(t,
		served.send(t, authorized(resolvePath, resolveBody(t, "example-public", "nope", "x"))),
		http.StatusNotFound, "not_found",
	)
	expectFailure(t,
		served.send(t, authorized(resolvePath, resolveBody(t, "example-public", "ut", "other", "x"))),
		http.StatusNotFound, "not_found",
	)

	if len(served.imgproxy.seen()) != 0 {
		t.Fatal("a failed resolution reached imgproxy")
	}
	if events := served.routeEvents(); len(events) != 0 {
		t.Fatalf("a refused resolution logged %+v", events)
	}
}

func TestAResolverThatLeavesTheAllowlistIsRefused(t *testing.T) {
	opened := newStore(t)
	opened.create(t, publicPolicy, mediaCredential)
	elsewhere := func(protocol.Resolver, registry.ResolverCredential, string, time.Duration, time.Time) (string, error) {
		return "https://elsewhere.example/example-bucket/originals/x?sig=1", nil
	}
	served := newApp(t, func(runtime *optimize.Runtime) {
		runtime.Registry = opened.registry
		runtime.Resolvers = resolversWith(opened.registry, elsewhere)
	})

	expectFailure(t, served.send(t, authorized(optimizePath, resolvedBody(t, "media", "x"))), http.StatusForbidden, "locator_not_allowed")
	expectFailure(t, served.send(t, authorized(resolvePath, resolveBody(t, "example-public", "media", "x"))), http.StatusForbidden, "locator_not_allowed")
}

func TestFailsTheOptimizationNotThePolicyReadWhenTheCredentialWillNotOpen(t *testing.T) {
	check := func(t *testing.T, served *app) {
		t.Helper()

		optimized := served.send(t, authorized(optimizePath, resolvedBody(t, "media", "file.one")))
		expectFailure(t, optimized, http.StatusBadGateway, "optimization_failed")

		resolved := served.send(t, authorized(resolvePath, resolveBody(t, "example-public", "media", "file.one")))
		expectFailure(t, resolved, http.StatusServiceUnavailable, "service_unavailable")

		// The Space still serves what needs no credential.
		template := served.send(t, authorized(resolvePath, resolveBody(t, "example-public", "ut", "example-project", "f")))
		if template.Code != http.StatusOK {
			t.Fatalf("a template resolution answered %d", template.Code)
		}
		if len(served.imgproxy.seen()) != 0 {
			t.Fatal("an optimization without a credential reached imgproxy")
		}
	}

	t.Run("a read that reports the credential unreadable", func(t *testing.T) {
		served, _ := publicApp(t, func(inner registry.Registry) registry.Registry {
			return credentialRegistry{Registry: inner, credential: registry.CredentialRead{Outcome: registry.CredentialUnreadable}}
		})
		check(t, served)
	})

	t.Run("a credential sealed under another key", func(t *testing.T) {
		opened := newStore(t)
		opened.create(t, publicPolicy, mediaCredential)
		otherKey := append([]byte{}, opened.key...)
		otherKey[0] ^= 0xff
		rekeyed := opened.open(t, otherKey)
		recorder := &presignRecorder{}

		served := newApp(t, func(runtime *optimize.Runtime) {
			runtime.Registry = rekeyed
			runtime.Resolvers = resolverService(rekeyed, recorder)
		})
		check(t, served)
		if len(recorder.asked()) != 0 {
			t.Fatalf("an unreadable credential presigned %v", recorder.asked())
		}
	})
}

func TestPresignsADeliveryLocatorForTheEdgeAndNeverStoresIt(t *testing.T) {
	served, presigned := publicApp(t, nil)

	response := served.send(t, authorized(resolvePath, resolveBody(t, "example-public", "media", "clip.mp4")))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d (body %s)", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("cache-control = %q", got)
	}
	if got := response.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("content-type = %q", got)
	}
	const wantS3 = `{"locator":"https://objects.example.test/example-bucket/originals/clip.mp4?X-Amz-Signature=sealed","expiresAt":"2026-09-09T12:10:00.000Z"}`
	if response.Body.String() != wantS3 {
		t.Fatalf("body = %s, want %s", response.Body.String(), wantS3)
	}
	if want := []string{"originals/clip.mp4 10m0s"}; !reflect.DeepEqual(presigned.asked(), want) {
		t.Fatalf("presigned = %v, want %v", presigned.asked(), want)
	}

	template := served.send(t, authorized(resolvePath, resolveBody(t, "example-public", "ut", "example-project", "f")))
	const wantTemplate = `{"locator":"https://example-project.ufs.sh/f/f","expiresAt":"2026-09-09T12:10:00.000Z"}`
	if template.Code != http.StatusOK || template.Body.String() != wantTemplate {
		t.Fatalf("template: status = %d, body = %s", template.Code, template.Body.String())
	}

	expectFailure(t, served.send(t, authorized(resolvePath, resolveBody(t, "missing", "ut", "x"))), http.StatusNotFound, "not_found")
	expectFailure(t, served.send(t, call{path: resolvePath, body: "{}", contentType: "application/json"}), http.StatusUnauthorized, "unauthorized")

	if len(served.imgproxy.seen()) != 0 {
		t.Fatal("a resolve request reached imgproxy")
	}
	if events := served.routeEvents(); len(events) != 0 {
		t.Fatalf("a resolve request logged %+v", events)
	}
}

func TestRejectsMalformedResolveRequests(t *testing.T) {
	served, _ := publicApp(t, nil)

	cases := map[string]call{
		"an empty object":         authorized(resolvePath, "{}"),
		"a missing reference":     authorized(resolvePath, marshal(t, object{"spaceId": "example-public", "resolverId": "ut"})),
		"an empty reference":      authorized(resolvePath, resolveBody(t, "example-public", "ut")),
		"an empty segment":        authorized(resolvePath, resolveBody(t, "example-public", "ut", "")),
		"an extra field":          authorized(resolvePath, marshal(t, object{"spaceId": "example-public", "resolverId": "ut", "reference": []string{"x"}, "lifetime": 5})),
		"a body that is not JSON": authorized(resolvePath, "nope"),
		"the wrong content type": {
			path: resolvePath, body: resolveBody(t, "example-public", "ut", "x"), authorization: "Bearer " + originToken, contentType: "text/plain",
		},
	}
	for name, request := range cases {
		t.Run(name, func(t *testing.T) {
			expectFailure(t, served.send(t, request), http.StatusBadRequest, "request_invalid")
		})
	}
}

func TestResolveAnswers503WhenTheDeploymentCannotResolve(t *testing.T) {
	opened := newStore(t)
	opened.create(t, publicPolicy, mediaCredential)
	body := resolveBody(t, "example-public", "ut", "example-project", "f")

	noResolvers := newApp(t, func(runtime *optimize.Runtime) { runtime.Registry = opened.registry })
	noRegistry := newApp(t, func(runtime *optimize.Runtime) {
		runtime.Resolvers = resolverService(opened.registry, &presignRecorder{})
	})
	registryDown := newApp(t, func(runtime *optimize.Runtime) {
		runtime.Registry = downRegistry{opened.registry}
		runtime.Resolvers = resolverService(opened.registry, &presignRecorder{})
	})
	presignFails := newApp(t, func(runtime *optimize.Runtime) {
		runtime.Registry = opened.registry
		runtime.Resolvers = resolversWith(opened.registry, func(protocol.Resolver, registry.ResolverCredential, string, time.Duration, time.Time) (string, error) {
			return "", errors.New("signing failed")
		})
	})

	for name, served := range map[string]*app{"no resolver service": noResolvers, "no registry": noRegistry, "a registry that is down": registryDown} {
		t.Run(name, func(t *testing.T) {
			expectFailure(t, served.send(t, authorized(resolvePath, body)), http.StatusServiceUnavailable, "service_unavailable")
		})
	}
	expectFailure(t,
		presignFails.send(t, authorized(resolvePath, resolveBody(t, "example-public", "media", "x"))),
		http.StatusServiceUnavailable, "service_unavailable",
	)

	// A resolve request is validated before the deployment is asked whether it can resolve.
	expectFailure(t, noResolvers.send(t, authorized(resolvePath, "{}")), http.StatusBadRequest, "request_invalid")
}

func TestOtherMethodsAndPathsAreNotServed(t *testing.T) {
	served, _ := publicApp(t, nil)

	for _, target := range []struct{ method, path string }{
		{http.MethodGet, optimizePath},
		{http.MethodPut, optimizePath},
		{http.MethodGet, resolvePath},
		{http.MethodPost, optimizePath + "/"},
		{http.MethodPost, "/internal/v1/optimize"},
	} {
		outgoing := httptest.NewRequest(target.method, "http://shutter.test"+target.path, strings.NewReader("{}"))
		outgoing.Header.Set("Authorization", "Bearer "+originToken)
		outgoing.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		served.router.ServeHTTP(recorder, outgoing)

		if recorder.Code != http.StatusNotFound {
			t.Fatalf("%s %s answered %d", target.method, target.path, recorder.Code)
		}
	}
}

// Pins how many statements each route sends Postgres: a registry read is one
// statement, with the named resolver's credential in the same one.
func TestSendsOneRegistryStatementPerRequest(t *testing.T) {
	policy := protocol.SpacePolicy{
		ID:             "example-public",
		RouteClass:     protocol.RoutePublic,
		Qualities:      []int{75},
		DefaultQuality: 75,
		AllowedSourceOrigins: []protocol.SourceOriginRule{
			{Origin: "https://sources.example.com"},
			{Origin: "https://objects.example.test", PathPrefix: "/example-bucket"},
		},
		Resolvers: []protocol.Resolver{
			{ID: "files", Type: protocol.ResolverTemplate, URL: "https://sources.example.com/{file}", Placeholders: []protocol.Placeholder{{Name: "file"}}},
			publicPolicy.Resolvers[1],
		},
	}
	opened := newStore(t)
	opened.create(t, policy, registry.ResolverCredentialInput{ResolverID: "media", AccessKeyID: "AKIA", SecretAccessKey: "secret"})

	recorder := &presignRecorder{}
	served := newApp(t, func(runtime *optimize.Runtime) {
		runtime.Registry = opened.registry
		runtime.Resolvers = resolverService(opened.registry, recorder)
		runtime.MasterStore = mastersAt("https://objects.example.test/example-bucket/master")
	})

	routes := []struct {
		name string
		call call
	}{
		{"optimize, located", authorized(optimizePath, optimizeBody(t, policy.ID, object{"type": "located", "sourceUrl": "https://sources.example.com/a.jpg"}))},
		{"optimize, master", authorized(optimizePath, optimizeBody(t, policy.ID, object{"type": "master", "sourceId": "a", "kind": "video"}))},
		{"optimize, template resolver", authorized(optimizePath, optimizeBody(t, policy.ID, object{"type": "resolved", "resolverId": "files", "reference": []string{"a.jpg"}}))},
		{"optimize, s3 resolver", authorized(optimizePath, optimizeBody(t, policy.ID, object{"type": "resolved", "resolverId": "media", "reference": []string{"a.jpg"}}))},
		{"resolve, s3 resolver", authorized(resolvePath, resolveBody(t, policy.ID, "media", "a.jpg"))},
		{"resolve, template resolver", authorized(resolvePath, resolveBody(t, policy.ID, "files", "a.jpg"))},
	}
	for _, route := range routes {
		opened.queries.reset()

		response := served.send(t, route.call)
		if response.Code != http.StatusOK {
			t.Fatalf("%s answered %d (body %s)", route.name, response.Code, response.Body.String())
		}
		if statements := opened.queries.count(); statements != 1 {
			t.Errorf("%s sent %d statements, want 1", route.name, statements)
		}
	}
	if want := []string{"originals/a.jpg 10m0s", "originals/a.jpg 10m0s"}; !reflect.DeepEqual(recorder.asked(), want) {
		t.Fatalf("presigned = %v, want %v", recorder.asked(), want)
	}
}
