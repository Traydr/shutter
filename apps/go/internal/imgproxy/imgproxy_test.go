package imgproxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var testConfig = Config{
	BaseURL: "http://shutter-imgproxy.railway.internal:8080",
	Key:     "736563726574",
	Salt:    "68656c6c6f",
	Secret:  strings.Repeat("s", 32),
}

func endpoint(t *testing.T) Endpoint {
	t.Helper()
	parsed, err := ParseConfig(testConfig)
	if err != nil {
		t.Fatal(err)
	}

	return parsed
}

// The expected URL is the one the Node Control's test pins (imgproxy.test.ts).
func TestBuildRequestLocksTheSignedWidthOnlyWebPRequestShape(t *testing.T) {
	request, err := BuildRequest(Optimization{
		SourceURL: "https://sources.example.com/private/test image.jpg?token=one",
		Width:     640,
		Quality:   75,
	}, endpoint(t))
	if err != nil {
		t.Fatal(err)
	}

	want := "http://shutter-imgproxy.railway.internal:8080/r5Knpd_ndnZRzYwoSB9U5jHdr6TSx5ziK0vWptLQkoA/rs:fit:640:0:0/q:75/" +
		"aHR0cHM6Ly9zb3VyY2VzLmV4YW1wbGUuY29tL3ByaXZhdGUvdGVzdCBpbWFnZS5qcGc_dG9rZW49b25l.webp"
	if request.URL != want {
		t.Fatalf("URL =\n%s\nwant\n%s", request.URL, want)
	}
	if request.Authorization != "Bearer "+strings.Repeat("s", 32) {
		t.Fatalf("Authorization = %q", request.Authorization)
	}
}

func TestBuildRequestRejectsUnsafeSourcesAndSizes(t *testing.T) {
	rejected := []Optimization{
		{SourceURL: "http://example.com/image.jpg", Width: 640, Quality: 75},
		{SourceURL: "https://user:password@example.com/image.jpg", Width: 640, Quality: 75},
		{SourceURL: "https://example.com/image.jpg#fragment", Width: 640, Quality: 75},
		{SourceURL: "file:///etc/passwd", Width: 640, Quality: 75},
		{SourceURL: "", Width: 640, Quality: 75},
		{SourceURL: "https://example.com/image.jpg", Width: 0, Quality: 75},
		{SourceURL: "https://example.com/image.jpg", Width: -1, Quality: 75},
		{SourceURL: "https://example.com/image.jpg", Width: 640, Quality: 0},
		{SourceURL: "https://example.com/image.jpg", Width: 640, Quality: 101},
	}
	for _, optimization := range rejected {
		if _, err := BuildRequest(optimization, endpoint(t)); !errors.Is(err, ErrOptimization) {
			t.Errorf("%+v: got %v", optimization, err)
		}
	}

	accepted := []string{
		"https://example.com/image.jpg#",
		"HTTPS://example.com/a@b.jpg?email=a@b",
	}
	for _, source := range accepted {
		if _, err := BuildRequest(Optimization{SourceURL: source, Width: 1, Quality: 100}, endpoint(t)); err != nil {
			t.Errorf("%q: %v", source, err)
		}
	}
}

func TestParseConfigDecodesTheSigningMaterialOnceAndNamesTheVariableItCannotUse(t *testing.T) {
	parsed := endpoint(t)
	if parsed.Origin != "http://shutter-imgproxy.railway.internal:8080" ||
		!bytes.Equal(parsed.Key, []byte("secret")) || !bytes.Equal(parsed.Salt, []byte("hello")) ||
		parsed.Authorization != "Bearer "+strings.Repeat("s", 32) {
		t.Fatalf("parsed = %+v", parsed)
	}

	with := func(change func(*Config)) Config {
		config := testConfig
		change(&config)

		return config
	}
	rejected := []struct {
		config   Config
		variable string
	}{
		{with(func(config *Config) { config.Key = "not-hex" }), VariableKey},
		{with(func(config *Config) { config.Key = "" }), VariableKey},
		{with(func(config *Config) { config.Salt = "abc" }), VariableSalt},
		{with(func(config *Config) { config.BaseURL = "http://imgproxy.internal:8080/path" }), VariableBaseURL},
		{with(func(config *Config) { config.BaseURL = "http://user@imgproxy.internal:8080" }), VariableBaseURL},
		{with(func(config *Config) { config.BaseURL = "http://imgproxy.internal:8080?x=1" }), VariableBaseURL},
		{with(func(config *Config) { config.BaseURL = "ftp://imgproxy.internal" }), VariableBaseURL},
		{with(func(config *Config) { config.BaseURL = "imgproxy.internal:8080" }), VariableBaseURL},
		{with(func(config *Config) { config.BaseURL = "http://127.1:8080" }), VariableBaseURL},
		{with(func(config *Config) { config.Secret = "short" }), VariableSecret},
	}
	for _, test := range rejected {
		_, err := ParseConfig(test.config)
		var configuration *ConfigurationError
		if !errors.As(err, &configuration) || configuration.Variable != test.variable {
			t.Errorf("%+v: got %v, want a ConfigurationError naming %s", test.config, err, test.variable)

			continue
		}
		for _, value := range []string{test.config.Key, test.config.Salt, test.config.Secret, test.config.BaseURL} {
			if value != "" && strings.Contains(configuration.Error(), value) {
				t.Errorf("the error for %s repeats a value", test.variable)
			}
		}
	}
}

func TestParseConfigSerializesTheOriginLikeABrowser(t *testing.T) {
	cases := map[string]string{
		"HTTP://Imgproxy.Internal:80/":   "http://imgproxy.internal",
		"https://imgproxy.internal:443":  "https://imgproxy.internal",
		"https://imgproxy.internal:8443": "https://imgproxy.internal:8443",
		"http://127.0.0.1:08080":         "http://127.0.0.1:8080",
		"http://[::1]:8080":              "http://[::1]:8080",
	}
	for baseURL, want := range cases {
		config := testConfig
		config.BaseURL = baseURL
		parsed, err := ParseConfig(config)
		if err != nil || parsed.Origin != want {
			t.Errorf("%q: got %q, %v; want %q", baseURL, parsed.Origin, err, want)
		}
	}
}

type testServer struct {
	url string
	mu  sync.Mutex
	// ports holds the client port of every request, in arrival order: one port per connection.
	ports []string
	// abandoned counts requests whose connection closed before the handler finished.
	abandoned atomic.Int32
}

func (server *testServer) connections() int {
	server.mu.Lock()
	defer server.mu.Unlock()

	seen := map[string]struct{}{}
	for _, port := range server.ports {
		seen[port] = struct{}{}
	}

	return len(seen)
}

func startServer(t *testing.T, respond http.HandlerFunc) *testServer {
	t.Helper()

	server := &testServer{}
	listening := httptest.NewUnstartedServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		_, port, _ := net.SplitHostPort(request.RemoteAddr)
		server.mu.Lock()
		server.ports = append(server.ports, port)
		server.mu.Unlock()
		respond(response, request)
	}))
	// imgproxy's own default: an idle connection closes after ten seconds.
	listening.Config.IdleTimeout = 10 * time.Second
	listening.Start()
	t.Cleanup(func() {
		listening.CloseClientConnections()
		listening.Close()
	})
	server.url = listening.URL

	return server
}

func fetch(t *testing.T, transport *Transport, url string) *Response {
	t.Helper()
	response, err := transport.Fetch(context.Background(), Request{URL: url, Authorization: "Bearer test"})
	if err != nil {
		t.Fatal(err)
	}

	return response
}

func text(t *testing.T, response *Response) string {
	t.Helper()
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}

	return string(body)
}

func TestTransportStreamsTheBodyWithItsHeadersAndReusesOneConnection(t *testing.T) {
	var authorization, userAgent atomic.Value
	server := startServer(t, func(response http.ResponseWriter, request *http.Request) {
		authorization.Store(request.Header.Get("Authorization"))
		userAgent.Store(request.Header.Get("User-Agent"))
		response.Header().Set("Content-Type", "image/webp")
		response.Header().Set("Content-Length", "4")
		_, _ = response.Write([]byte("RIFF"))
	})
	transport := NewTransport(0)
	defer transport.Close()

	for range 3 {
		response := fetch(t, transport, server.url+"/signed/path")
		if response.Status != 200 || !response.OK() ||
			response.Header.Get("Content-Type") != "image/webp" || response.Header.Get("Content-Length") != "4" {
			t.Fatalf("response = %d %v", response.Status, response.Header)
		}
		if body := text(t, response); body != "RIFF" {
			t.Fatalf("body = %q", body)
		}
	}

	if authorization.Load() != "Bearer test" || userAgent.Load() != "" {
		t.Fatalf("Authorization = %q, User-Agent = %q", authorization.Load(), userAgent.Load())
	}
	if server.connections() != 1 {
		t.Fatalf("used %d connections", server.connections())
	}
}

func TestTransportClosesAnIdleConnectionBeforeImgproxyWould(t *testing.T) {
	server := startServer(t, func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write([]byte("ok"))
	})
	transport := NewTransport(50 * time.Millisecond)
	defer transport.Close()

	text(t, fetch(t, transport, server.url+"/one"))
	time.Sleep(200 * time.Millisecond)
	text(t, fetch(t, transport, server.url+"/two"))

	if server.connections() != 2 {
		t.Fatalf("used %d connections", server.connections())
	}
}

func TestTransportKeepsAConnectionWaitingOnASlowRenderOpenPastTheIdleLimit(t *testing.T) {
	server := startServer(t, func(response http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = response.Write([]byte("rendered"))
	})
	transport := NewTransport(50 * time.Millisecond)
	defer transport.Close()

	if body := text(t, fetch(t, transport, server.url+"/slow")); body != "rendered" {
		t.Fatalf("body = %q", body)
	}
}

func TestTransportAbandonsTheRequestWhenTheCallerLeaves(t *testing.T) {
	server := &testServer{}
	left := make(chan struct{})
	server = startServer(t, func(_ http.ResponseWriter, request *http.Request) {
		// Never answers: the render is still running when the caller leaves.
		<-request.Context().Done()
		server.abandoned.Add(1)
		close(left)
	})
	transport := NewTransport(0)
	defer transport.Close()

	ctx, cancel := context.WithCancel(context.Background())
	failed := make(chan error, 1)
	go func() {
		_, err := transport.Fetch(ctx, Request{URL: server.url + "/abandoned", Authorization: "Bearer test"})
		failed <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	if err := <-failed; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatal("the server never saw the connection close")
	}
	if server.abandoned.Load() != 1 {
		t.Fatalf("abandoned = %d", server.abandoned.Load())
	}
}

func TestTransportEndsAnExchangeThatOutlivesItsLimitBodyIncluded(t *testing.T) {
	server := startServer(t, func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "image/webp")
		_, _ = response.Write([]byte("RI"))
		response.(http.Flusher).Flush()
		<-request.Context().Done()
	})
	transport := NewTransport(0)
	transport.limit = 100 * time.Millisecond
	defer transport.Close()

	response := fetch(t, transport, server.url+"/stalled")
	defer response.Body.Close()
	if _, err := io.ReadAll(response.Body); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestTransportRefusesAnEncodedBodyRatherThanPassOnBytesItCannotDescribe(t *testing.T) {
	var acceptEncoding atomic.Value
	server := startServer(t, func(response http.ResponseWriter, request *http.Request) {
		acceptEncoding.Store(request.Header.Get("Accept-Encoding"))
		response.Header().Set("Content-Type", "image/webp")
		response.Header().Set("Content-Encoding", "gzip")
		_, _ = response.Write([]byte("compressed"))
	})
	transport := NewTransport(0)
	defer transport.Close()

	_, err := transport.Fetch(context.Background(), Request{URL: server.url + "/encoded", Authorization: "Bearer test"})
	if !errors.Is(err, ErrEncodedBody) {
		t.Fatalf("got %v", err)
	}
	if acceptEncoding.Load() != "" {
		t.Fatalf("Accept-Encoding = %q", acceptEncoding.Load())
	}
}

func TestTransportPassesANonOKStatusThroughForTheCallerToFail(t *testing.T) {
	server := startServer(t, func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/rejected":
			response.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = response.Write([]byte("bad source"))
		case "/redirect":
			http.Redirect(response, request, "/rejected", http.StatusFound)
		default:
			response.WriteHeader(http.StatusNoContent)
		}
	})
	transport := NewTransport(0)
	defer transport.Close()

	rejected := fetch(t, transport, server.url+"/rejected")
	defer rejected.Body.Close()
	if rejected.Status != 422 || rejected.OK() {
		t.Fatalf("status = %d", rejected.Status)
	}

	redirected := fetch(t, transport, server.url+"/redirect")
	defer redirected.Body.Close()
	if redirected.Status != 302 || redirected.OK() {
		t.Fatalf("a redirect was followed: status = %d", redirected.Status)
	}

	if _, err := transport.Fetch(context.Background(), Request{URL: server.url + "/empty", Authorization: "Bearer test"}); !errors.Is(err, ErrBodilessStatus) {
		t.Fatalf("got %v", err)
	}
}
