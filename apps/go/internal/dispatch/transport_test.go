package dispatch

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"shutter/internal/protocol"
)

func TestHTTPWakeSendsTheBearerTokenOnAConnectionItDoesNotKeepAlive(t *testing.T) {
	type received struct {
		method        string
		path          string
		authorization string
		closes        bool
		length        int64
	}
	seen := make(chan received, 1)
	executor := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		seen <- received{
			method:        request.Method,
			path:          request.URL.Path,
			authorization: request.Header.Get("Authorization"),
			closes:        request.Close,
			length:        request.ContentLength,
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(idleReply))
	}))
	defer executor.Close()

	reply, err := NewHTTPWakeRequest()(context.Background(), executor.URL+protocol.WakeRoute, testToken)
	if err != nil {
		t.Fatal(err)
	}

	if want := (WakeReply{Status: 200, Body: idleReply}); reply != want {
		t.Fatalf("reply = %+v, want %+v", reply, want)
	}
	want := received{method: "POST", path: "/internal/v1/run-once", authorization: "Bearer " + testToken, closes: true}
	if got := <-seen; got != want {
		t.Fatalf("the Executor received %+v, want %+v", got, want)
	}
}

func TestHTTPWakeComesThroughAResetAndA502ToTheExecutorsAnswer(t *testing.T) {
	var requests atomic.Int32
	executor := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		switch requests.Add(1) {
		case 1:
			connection, _, err := writer.(http.Hijacker).Hijack()
			if err == nil {
				_ = connection.Close()
			}
		case 2:
			writer.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = writer.Write([]byte(processedReply))
		}
	}))
	defer executor.Close()

	woken := Wake(context.Background(), WakeTarget{
		BaseURL:     executor.URL,
		Token:       testToken,
		Request:     NewHTTPWakeRequest(),
		Timeout:     5 * time.Second,
		RetryDelays: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
	})

	if want := (WakeOutcome{Completed: true, Result: protocol.ResultProcessed, Attempts: 3}); woken != want {
		t.Fatalf("woken = %+v, want %+v", woken, want)
	}
}

func TestHTTPWakeFailsWhenNothingIsListeningWhichAWakeRetries(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := "http://" + listener.Addr().String()
	_ = listener.Close()

	if _, err := NewHTTPWakeRequest()(context.Background(), address+protocol.WakeRoute, testToken); err == nil {
		t.Fatal("a wake to a closed port succeeded")
	}

	attempt := SendWake(context.Background(), WakeTarget{
		BaseURL: address, Token: testToken, Request: NewHTTPWakeRequest(), Timeout: 5 * time.Second,
	})
	if want := (WakeAttempt{Outcome: AttemptUnavailable, Fault: WakeFault{ErrorType: ErrorTypeRequest}}); attempt != want {
		t.Fatalf("attempt = %+v, want %+v", attempt, want)
	}
}

func TestHTTPWakeRefusesAReplyThatIsTooLarge(t *testing.T) {
	executor := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(strings.Repeat("x", MaxWakeReplyBytes+1)))
	}))
	defer executor.Close()

	if _, err := NewHTTPWakeRequest()(context.Background(), executor.URL, testToken); err != errReplyTooLarge {
		t.Fatalf("err = %v, want %v", err, errReplyTooLarge)
	}
}

func TestHTTPWakeReadsAReplyAtTheLimit(t *testing.T) {
	body := strings.Repeat("x", MaxWakeReplyBytes)
	executor := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(body))
	}))
	defer executor.Close()

	reply, err := NewHTTPWakeRequest()(context.Background(), executor.URL, testToken)
	if err != nil || reply.Body != body {
		t.Fatalf("reply of %d bytes, err %v", len(reply.Body), err)
	}
}

func TestHTTPWakeDoesNotFollowARedirect(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	executor := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, other.URL, http.StatusTemporaryRedirect)
	}))
	defer executor.Close()

	reply, err := NewHTTPWakeRequest()(context.Background(), executor.URL, testToken)
	if err != nil || reply.Status != http.StatusTemporaryRedirect {
		t.Fatalf("reply = %+v, err %v", reply, err)
	}
	if elsewhere.Load() != 0 {
		t.Fatal("the wake followed the redirect, taking its token along")
	}
}

func TestHTTPWakeEndsWhenItsContextDoes(t *testing.T) {
	release := make(chan struct{})
	executor := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer executor.Close()
	defer close(release)

	attempt := SendWake(context.Background(), WakeTarget{
		BaseURL: executor.URL, Token: testToken, Request: NewHTTPWakeRequest(), Timeout: 50 * time.Millisecond,
	})

	if want := (WakeAttempt{Outcome: AttemptRefused, Fault: WakeFault{ErrorType: ErrorTypeTimeout}}); attempt != want {
		t.Fatalf("attempt = %+v, want %+v", attempt, want)
	}
}
