package control

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

// emitted is one event a recordingLogger received.
type emitted struct {
	level telemetry.Level
	event protocol.Event
}

// recordingLogger keeps every event, as the service's logger would receive it.
type recordingLogger struct {
	mutex  sync.Mutex
	events []emitted
	// flush, when set, is what Shutdown runs.
	flush func(ctx context.Context) error
}

func (logger *recordingLogger) Emit(level telemetry.Level, event protocol.Event) {
	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	logger.events = append(logger.events, emitted{level, event})
}

func (logger *recordingLogger) Shutdown(ctx context.Context) error {
	if logger.flush != nil {
		return logger.flush(ctx)
	}

	return nil
}

func (logger *recordingLogger) all() []emitted {
	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	return append([]emitted(nil), logger.events...)
}

// last returns the newest event with the name.
func (logger *recordingLogger) last(t *testing.T, name string) emitted {
	t.Helper()

	events := logger.all()
	for index := len(events) - 1; index >= 0; index-- {
		if events[index].event.Event == name {
			return events[index]
		}
	}
	t.Fatalf("no %s event was emitted", name)

	return emitted{}
}

// wire is a response as it crossed a real connection.
type wire struct {
	status int
	header http.Header
	body   string
}

// exchange sends one raw HTTP/1.1 request to a server and reads the response.
// Writing the request line by hand reaches paths a client library would rewrite.
func exchange(t *testing.T, server *httptest.Server, request string) wire {
	t.Helper()

	connection, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close() }()
	_ = connection.SetDeadline(time.Now().Add(10 * time.Second))

	if _, err := io.WriteString(connection, request); err != nil {
		t.Fatal(err)
	}

	method, _, _ := strings.Cut(request, " ")
	response, err := http.ReadResponse(bufio.NewReader(connection), &http.Request{Method: method})
	if err != nil {
		t.Fatalf("read the response to %q: %v", request, err)
	}
	defer func() { _ = response.Body.Close() }()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}

	return wire{status: response.StatusCode, header: response.Header, body: string(body)}
}

func head(method string, target string, headers []string) string {
	var out strings.Builder
	out.WriteString(method + " " + target + " HTTP/1.1\r\nHost: control.test\r\nConnection: close\r\n")
	for _, header := range headers {
		out.WriteString(header + "\r\n")
	}

	return out.String()
}

// bare is the text of a request without a body.
func bare(method string, target string, headers ...string) string {
	return head(method, target, headers) + "\r\n"
}

// withBody is the text of a request with a body of declared length.
func withBody(method string, target string, body string, headers ...string) string {
	return head(method, target, append(headers, "Content-Length: "+strconv.Itoa(len(body)))) + "\r\n" + body
}

// chunked is the text of a request whose body is sent in one chunk, without a declared length.
func chunked(method string, target string, body string, headers ...string) string {
	return head(method, target, append(headers, "Transfer-Encoding: chunked")) + "\r\n" +
		strconv.FormatInt(int64(len(body)), 16) + "\r\n" + body + "\r\n0\r\n\r\n"
}
