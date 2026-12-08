package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shutter/executor/internal/protocol"
)

const mib = 1024 * 1024

func TestProxyForwardsARangeWithTheExactBytesAndNoneOfTheOriginsHeaders(t *testing.T) {
	content := pattern(5000)
	source := newOrigin(t, serveRanges(content))
	proxy := openProxy(t, context.Background(), source, mib)

	response, body, err := get(t, proxy, http.MethodGet, proxy.URL, "bytes=100-299")
	if err != nil || response.StatusCode != http.StatusPartialContent || !bytes.Equal(body, content[100:300]) {
		t.Fatalf("got %v, status %d, %d bytes", err, response.StatusCode, len(body))
	}
	if response.Header.Get("Content-Range") != "bytes 100-299/5000" || response.Header.Get("X-Origin-Secret") != "" {
		t.Fatalf("headers %v", response.Header)
	}
	if forwarded := source.ranges()[1]; forwarded != "bytes=100-299" {
		t.Fatalf("forwarded %q", forwarded)
	}
	if proxy.Outcome() != nil {
		t.Fatalf("outcome %+v", proxy.Outcome())
	}
}

func TestProxyServesTheOpenEndedRangeAndThePlainRequestFfmpegCanSend(t *testing.T) {
	content := pattern(5000)
	proxy := openProxy(t, context.Background(), newOrigin(t, serveRanges(content)), mib)

	response, body, err := get(t, proxy, http.MethodGet, proxy.URL, "bytes=4000-")
	if err != nil || response.StatusCode != http.StatusPartialContent || !bytes.Equal(body, content[4000:]) {
		t.Fatalf("open-ended: %v, status %d, %d bytes", err, response.StatusCode, len(body))
	}

	response, body, err = get(t, proxy, http.MethodGet, proxy.URL, "")
	if err != nil || response.StatusCode != http.StatusOK || !bytes.Equal(body, content) || response.Header.Get("Content-Range") != "" {
		t.Fatalf("plain: %v, status %d, %d bytes", err, response.StatusCode, len(body))
	}
}

func TestProxyAnswersOnlyGetsForItsOwnPath(t *testing.T) {
	source := newOrigin(t, serveRanges(pattern(5000)))
	proxy := openProxy(t, context.Background(), source, mib)

	for name, test := range map[string]struct {
		method, url, byteRange string
		status                 int
	}{
		"another method":        {http.MethodPost, proxy.URL, "", http.StatusMethodNotAllowed},
		"another path":          {http.MethodGet, proxy.URL + "x", "", http.StatusNotFound},
		"a query on the path":   {http.MethodGet, proxy.URL + "?a=1", "", http.StatusNotFound},
		"a range past the end":  {http.MethodGet, proxy.URL, "bytes=5000-", http.StatusRequestedRangeNotSatisfiable},
		"a suffix range":        {http.MethodGet, proxy.URL, "bytes=-100", http.StatusRequestedRangeNotSatisfiable},
		"more than one range":   {http.MethodGet, proxy.URL, "bytes=0-1,3-4", http.StatusRequestedRangeNotSatisfiable},
		"a range in other unit": {http.MethodGet, proxy.URL, "items=0-1", http.StatusRequestedRangeNotSatisfiable},
	} {
		response, _, err := get(t, proxy, test.method, test.url, test.byteRange)
		if err != nil || response.StatusCode != test.status {
			t.Errorf("%s: got %v, status %v, want %d", name, err, response, test.status)
		}
	}

	if len(source.seen()) != 1 || proxy.Outcome() != nil {
		t.Fatalf("%d origin requests, outcome %+v", len(source.seen()), proxy.Outcome())
	}
}

func TestProxyPullsALongReadInWindowsThatDoubleUpToTheCap(t *testing.T) {
	content := pattern(13 * mib)
	source := newOrigin(t, serveRanges(content))
	proxy := openProxy(t, context.Background(), source, 64*mib)

	_, body, err := get(t, proxy, http.MethodGet, proxy.URL, "bytes=1000-")
	if err != nil || !bytes.Equal(body, content[1000:]) {
		t.Fatalf("got %v, %d bytes", err, len(body))
	}

	want := []string{"bytes=0-0"}
	start := int64(1000)
	for _, length := range []int64{256 * 1024, 512 * 1024, mib, 2 * mib, 4 * mib, 4 * mib} {
		want = append(want, fmt.Sprintf("bytes=%d-%d", start, start+length-1))
		start += length
	}
	want = append(want, fmt.Sprintf("bytes=%d-%d", start, len(content)-1))
	if got := source.ranges(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("windows\n got %v\nwant %v", got, want)
	}
}

// partial opens a read and returns once it has received n body bytes, leaving the response open.
func partial(t *testing.T, proxy *Proxy, byteRange string, n int) (disconnect func()) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, proxy.URL, nil)
	request.Header.Set("Range", byteRange)
	response, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	if _, err := io.ReadFull(response.Body, make([]byte, n)); err != nil {
		stop()
		t.Fatal(err)
	}

	return func() {
		stop()
		response.Body.Close()
	}
}

func TestProxyRequestsNoFurtherWindowOnceFfmpegDisconnects(t *testing.T) {
	source := newOrigin(t, serveRanges(pattern(64*mib)))
	proxy := openProxy(t, context.Background(), source, 128*mib)

	disconnect := partial(t, proxy, "bytes=0-", 1000)
	disconnect()
	proxy.Idle()
	requested := len(source.seen())
	time.Sleep(100 * time.Millisecond)
	// The probe, then at most the windows the loopback socket buffers could swallow: never the whole source.
	if after := len(source.seen()); after != requested || after > 6 {
		t.Fatalf("%d origin requests, then %d", requested, after)
	}
	if proxy.Outcome() != nil {
		t.Fatalf("a reader leaving mid-body recorded %+v", proxy.Outcome())
	}
}

func TestProxyFallsBackOnceItHasAskedForACopyOfTheSourcePlusTheSlack(t *testing.T) {
	source := newOrigin(t, serveRanges(pattern(mib)))
	proxy := openProxy(t, context.Background(), source, 8*mib)

	// Each abandoned read still charges its first window: 256 KiB a time against 1 MiB + 16 MiB.
	for range 80 {
		if proxy.Outcome() != nil {
			break
		}
		response, _, _ := get(t, proxy, http.MethodGet, proxy.URL, "bytes=0-262143")
		if response != nil && response.StatusCode == http.StatusServiceUnavailable {
			break
		}
	}

	outcome := proxy.Outcome()
	if outcome == nil || outcome.Failure != nil {
		t.Fatalf("outcome %+v, want a fallback", outcome)
	}
	if asked := len(source.seen()) - 1; asked > 68 {
		t.Fatalf("asked the origin for %d windows, more than the budget allows", asked)
	}
}

func TestProxyFallsBackAfterItsRequestBudget(t *testing.T) {
	source := newOrigin(t, serveRanges(pattern(5000)))
	proxy := openProxy(t, context.Background(), source, mib)

	for range ProxyMaxRequests + 5 {
		if response, _, _ := get(t, proxy, http.MethodGet, proxy.URL, "bytes=0-0"); response == nil || response.StatusCode != http.StatusPartialContent {
			break
		}
	}

	outcome := proxy.Outcome()
	if outcome == nil || outcome.Failure != nil {
		t.Fatalf("outcome %+v, want a fallback", outcome)
	}
	// The probe was made before the proxy existed and does not count.
	if forwarded := len(source.seen()) - 1; forwarded != ProxyMaxRequests {
		t.Fatalf("forwarded %d requests, want exactly %d", forwarded, ProxyMaxRequests)
	}
}

func TestProxyReChecksTheAllowlistWhenAForwardedRangeIsRedirected(t *testing.T) {
	content := pattern(5000)
	elsewhere := newOrigin(t, serveRanges(content))
	var redirecting atomic.Bool
	source := newOrigin(t, func(response http.ResponseWriter, request *http.Request) {
		if redirecting.Load() {
			http.Redirect(response, request, elsewhere.URL+"/internal", http.StatusFound)

			return
		}
		serveRanges(content)(response, request)
	})
	proxy := openProxy(t, context.Background(), source, mib)
	redirecting.Store(true)

	if _, _, err := get(t, proxy, http.MethodGet, proxy.URL, "bytes=0-99"); err == nil {
		t.Fatal("the read succeeded")
	}
	outcome := proxy.Outcome()
	if outcome == nil || outcome.Failure == nil || outcome.Failure.Code != protocol.FailureSourceMissing || outcome.Failure.Retryable {
		t.Fatalf("outcome %+v, want a terminal failure", outcome)
	}
	if len(elsewhere.seen()) != 0 {
		t.Fatal("the redirect target was fetched")
	}
}

func TestProxyFollowsAnAllowlistedRedirectAndCountsEachHop(t *testing.T) {
	content := pattern(5000)
	source := newOrigin(t, func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/video.mp4" && request.Header.Get("Range") != "bytes=0-0" {
			http.Redirect(response, request, "/moved.mp4", http.StatusTemporaryRedirect)

			return
		}
		serveRanges(content)(response, request)
	})
	proxy := openProxy(t, context.Background(), source, mib)

	_, body, err := get(t, proxy, http.MethodGet, proxy.URL, "bytes=10-19")
	if err != nil || !bytes.Equal(body, content[10:20]) {
		t.Fatalf("got %v, %d bytes", err, len(body))
	}
	proxy.mu.Lock()
	counted := proxy.requests
	proxy.mu.Unlock()
	if counted != 2 {
		t.Fatalf("counted %d origin requests for one redirected window, want 2", counted)
	}
}

func TestProxyStopsWhenTheOriginStopsAnsweringTheExactRange(t *testing.T) {
	content := pattern(5000)
	answers := map[string]struct {
		answer func(http.ResponseWriter)
		check  func(*ProxyOutcome) bool
	}{
		"the whole body": {
			func(response http.ResponseWriter) { _, _ = response.Write(content) },
			func(outcome *ProxyOutcome) bool { return outcome.Failure == nil },
		},
		"another span": {
			func(response http.ResponseWriter) {
				response.Header().Set("Content-Range", "bytes 0-99/5000")
				response.WriteHeader(http.StatusPartialContent)
				_, _ = response.Write(content[:100])
			},
			func(outcome *ProxyOutcome) bool { return outcome.Failure == nil },
		},
		"a server error": {
			func(response http.ResponseWriter) { response.WriteHeader(http.StatusBadGateway) },
			func(outcome *ProxyOutcome) bool { return outcome.Failure != nil && outcome.Failure.Retryable },
		},
		"gone": {
			func(response http.ResponseWriter) { response.WriteHeader(http.StatusNotFound) },
			func(outcome *ProxyOutcome) bool { return outcome.Failure != nil && !outcome.Failure.Retryable },
		},
	}
	for name, test := range answers {
		var changed atomic.Bool
		source := newOrigin(t, func(response http.ResponseWriter, request *http.Request) {
			if changed.Load() {
				test.answer(response)

				return
			}
			serveRanges(content)(response, request)
		})
		proxy := openProxy(t, context.Background(), source, mib)
		changed.Store(true)

		if _, _, err := get(t, proxy, http.MethodGet, proxy.URL, "bytes=200-299"); err == nil {
			t.Errorf("%s: the read succeeded", name)
		}
		if outcome := proxy.Outcome(); outcome == nil || !test.check(outcome) {
			t.Errorf("%s: outcome %+v", name, outcome)
		}
		if response, _, _ := get(t, proxy, http.MethodGet, proxy.URL, "bytes=0-1"); response == nil || response.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s: a settled proxy answered %v", name, response)
		}
	}
}

// blockingOrigin answers the probe and then holds every other request open until released.
func blockingOrigin(t *testing.T, content []byte) (*origin, func()) {
	t.Helper()
	release := make(chan struct{})
	var once sync.Once
	source := newOrigin(t, func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Range") == "bytes=0-0" {
			serveRanges(content)(response, request)

			return
		}
		select {
		case <-release:
		case <-request.Context().Done():
		}
	})
	free := func() { once.Do(func() { close(release) }) }
	t.Cleanup(free)

	return source, free
}

func TestProxyFallsBackWhenFfmpegOpensMoreThanFourReadsAtOnce(t *testing.T) {
	source, _ := blockingOrigin(t, pattern(5000))
	proxy := openProxy(t, context.Background(), source, mib)

	for range ProxyMaxConcurrentRequests {
		go func() { _, _, _ = get(t, proxy, http.MethodGet, proxy.URL, "bytes=10-19") }()
	}
	for deadline := time.Now().Add(5 * time.Second); len(source.seen()) < 1+ProxyMaxConcurrentRequests; {
		if time.Now().After(deadline) {
			t.Fatal("the reads did not reach the origin")
		}
		time.Sleep(5 * time.Millisecond)
	}

	response, _, err := get(t, proxy, http.MethodGet, proxy.URL, "bytes=10-19")
	if err != nil || response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("the fifth read: %v, %v", err, response)
	}
	if outcome := proxy.Outcome(); outcome == nil || outcome.Failure != nil {
		t.Fatalf("outcome %+v, want a fallback", outcome)
	}
}

func TestProxyFailsAStalledRangeAsARetryableTimeout(t *testing.T) {
	source, _ := blockingOrigin(t, pattern(5000))
	proxy := openProxy(t, context.Background(), source, mib)
	shorten(t, &IdleTimeout, 50*time.Millisecond)

	if _, _, err := get(t, proxy, http.MethodGet, proxy.URL, "bytes=10-19"); err == nil {
		t.Fatal("the read succeeded")
	}
	outcome := proxy.Outcome()
	if outcome == nil || outcome.Failure == nil || !outcome.Failure.Retryable || outcome.Failure.Message != "source request timed out" {
		t.Fatalf("outcome %+v, want a retryable timeout", outcome)
	}
}

func TestProxyFallsBackWhenFfmpegGivesUpOnAReadTheOriginHasNotAnswered(t *testing.T) {
	source, _ := blockingOrigin(t, pattern(5000))
	proxy := openProxy(t, context.Background(), source, mib)

	ctx, giveUp := context.WithCancel(context.Background())
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, proxy.URL, nil)
	request.Header.Set("Range", "bytes=10-19")
	time.AfterFunc(100*time.Millisecond, giveUp)
	if _, err := http.DefaultTransport.RoundTrip(request); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}

	proxy.Idle()
	if outcome := proxy.Outcome(); outcome == nil || outcome.Failure != nil {
		t.Fatalf("outcome %+v, want a fallback", outcome)
	}
}

func TestProxyAbortsOriginRequestsWhenTheAttemptIsAbandoned(t *testing.T) {
	source, _ := blockingOrigin(t, pattern(5000))
	ctx, abort := context.WithCancelCause(context.Background())
	proxy := openProxy(t, ctx, source, mib)

	time.AfterFunc(100*time.Millisecond, func() { abort(errors.New("attempt abandoned")) })
	if _, _, err := get(t, proxy, http.MethodGet, proxy.URL, "bytes=10-19"); err == nil {
		t.Fatal("the read succeeded")
	}
	proxy.Idle()
	// Whatever fails once the attempt is abandoned says nothing about the source.
	if proxy.Outcome() != nil {
		t.Fatalf("outcome %+v", proxy.Outcome())
	}
}

func TestProxyStopsListeningWhenClosed(t *testing.T) {
	proxy := openProxy(t, context.Background(), newOrigin(t, serveRanges(pattern(5000))), mib)
	proxy.Close()
	proxy.Close()
	if _, _, err := get(t, proxy, http.MethodGet, proxy.URL, "bytes=0-1"); err == nil {
		t.Fatal("a closed proxy answered")
	}
}
