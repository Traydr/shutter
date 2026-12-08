package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"shutter/executor/internal/protocol"
)

// pattern is n bytes that differ at every offset a test could confuse.
func pattern(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(i*31 + i>>8)
	}

	return out
}

// origin is a TLS source origin that records the requests it receives.
type origin struct {
	*httptest.Server
	mu       sync.Mutex
	requests []*http.Request
}

func newOrigin(t *testing.T, handler func(http.ResponseWriter, *http.Request)) *origin {
	t.Helper()
	recorded := &origin{}
	recorded.Server = httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		recorded.mu.Lock()
		recorded.requests = append(recorded.requests, request)
		recorded.mu.Unlock()
		handler(response, request)
	}))
	t.Cleanup(recorded.Close)

	return recorded
}

func (o *origin) seen() []*http.Request {
	o.mu.Lock()
	defer o.mu.Unlock()

	return append([]*http.Request(nil), o.requests...)
}

func (o *origin) ranges() []string {
	var ranges []string
	for _, request := range o.seen() {
		ranges = append(ranges, request.Header.Get("Range"))
	}

	return ranges
}

func (o *origin) download(t *testing.T, path string, maxBytes int64) Download {
	t.Helper()

	return Download{
		Request: Request{
			Locator:         o.URL + path,
			AllowedOrigins:  []protocol.SourceOriginRule{{Origin: o.URL}},
			Client:          o.Client(),
			MaxBytes:        maxBytes,
			TooLargeMessage: "source exceeds limit",
		},
		Destination: filepath.Join(t.TempDir(), "source"),
	}
}

// serveRanges answers like a range-capable origin holding content.
func serveRanges(content []byte) func(http.ResponseWriter, *http.Request) {
	return func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("X-Origin-Secret", "must not reach ffmpeg")
		http.ServeContent(response, request, "", time.Time{}, bytes.NewReader(content))
	}
}

func shorten[T any](t *testing.T, target *T, value T) {
	t.Helper()
	previous := *target
	*target = value
	t.Cleanup(func() { *target = previous })
}

func wantFailure(t *testing.T, err error, code protocol.FailureCode, retryable bool) {
	t.Helper()
	var failure *protocol.ProcessingFailure
	if !errors.As(err, &failure) || failure.Code != code || failure.Retryable != retryable {
		t.Fatalf("got %v, want %s (retryable %v)", err, code, retryable)
	}
}

func TestDownloadWritesTheWholeSource(t *testing.T) {
	content := pattern(300_000)
	source := newOrigin(t, func(response http.ResponseWriter, _ *http.Request) { _, _ = response.Write(content) })
	download := source.download(t, "/video.mp4?sig=1", 1<<20)
	if err := DownloadSource(context.Background(), download); err != nil {
		t.Fatal(err)
	}

	saved, _ := os.ReadFile(download.Destination)
	if !bytes.Equal(saved, content) {
		t.Fatalf("saved %d bytes, want %d", len(saved), len(content))
	}
	if request := source.seen()[0]; request.URL.RequestURI() != "/video.mp4?sig=1" || request.Header.Get("Range") != "" {
		t.Fatalf("requested %s with Range %q", request.URL.RequestURI(), request.Header.Get("Range"))
	}
}

func TestDownloadFollowsAnAllowlistedRedirectAndRejectsAThird(t *testing.T) {
	source := newOrigin(t, func(response http.ResponseWriter, request *http.Request) {
		hop, _ := strconv.Atoi(request.URL.Query().Get("hop"))
		if hop > 0 {
			http.Redirect(response, request, fmt.Sprintf("/video.mp4?hop=%d", hop-1), http.StatusFound)

			return
		}
		_, _ = response.Write([]byte("video"))
	})

	download := source.download(t, "/video.mp4?hop=2", 1<<20)
	if err := DownloadSource(context.Background(), download); err != nil {
		t.Fatal(err)
	}
	if saved, _ := os.ReadFile(download.Destination); string(saved) != "video" {
		t.Fatalf("saved %q", saved)
	}

	err := DownloadSource(context.Background(), source.download(t, "/video.mp4?hop=3", 1<<20))
	wantFailure(t, err, protocol.FailureSourceMissing, false)
}

func TestDownloadRejectsARedirectOffTheAllowlistWithoutFetchingIt(t *testing.T) {
	elsewhere := newOrigin(t, func(response http.ResponseWriter, _ *http.Request) { _, _ = response.Write([]byte("secret")) })
	source := newOrigin(t, func(response http.ResponseWriter, request *http.Request) {
		http.Redirect(response, request, elsewhere.URL+"/internal", http.StatusFound)
	})

	err := DownloadSource(context.Background(), source.download(t, "/video.mp4", 1<<20))
	wantFailure(t, err, protocol.FailureSourceMissing, false)
	if len(elsewhere.seen()) != 0 {
		t.Fatal("the redirect target was fetched")
	}
}

func TestDownloadRefusesALocatorOffTheAllowlist(t *testing.T) {
	source := newOrigin(t, func(http.ResponseWriter, *http.Request) {})
	download := source.download(t, "/video.mp4", 1<<20)
	download.AllowedOrigins = []protocol.SourceOriginRule{{Origin: source.URL, PathPrefix: "/media"}}
	wantFailure(t, DownloadSource(context.Background(), download), protocol.FailureSourceMissing, false)
	if len(source.seen()) != 0 {
		t.Fatal("the source was fetched")
	}
}

func TestDownloadClassifiesOriginAnswers(t *testing.T) {
	for status, retryable := range map[int]bool{
		http.StatusNotFound:            false,
		http.StatusGone:                false,
		http.StatusForbidden:           true,
		http.StatusInternalServerError: true,
	} {
		source := newOrigin(t, func(response http.ResponseWriter, _ *http.Request) { response.WriteHeader(status) })
		err := DownloadSource(context.Background(), source.download(t, "/video.mp4", 1<<20))
		wantFailure(t, err, protocol.FailureSourceMissing, retryable)
	}
}

func TestDownloadEnforcesTheSizeLimit(t *testing.T) {
	declared := newOrigin(t, func(response http.ResponseWriter, _ *http.Request) { _, _ = response.Write(pattern(2000)) })
	err := DownloadSource(context.Background(), declared.download(t, "/big", 1000))
	wantFailure(t, err, protocol.FailureSourceTooLarge, false)

	// No Content-Length to go by: the limit holds on the bytes that arrive.
	streamed := newOrigin(t, func(response http.ResponseWriter, _ *http.Request) {
		for range 4 {
			_, _ = response.Write(pattern(500))
			response.(http.Flusher).Flush()
		}
	})
	err = DownloadSource(context.Background(), streamed.download(t, "/big", 1000))
	wantFailure(t, err, protocol.FailureSourceTooLarge, false)
}

func TestDownloadTimesOutAnOriginThatNeverAnswers(t *testing.T) {
	shorten(t, &IdleTimeout, 50*time.Millisecond)
	source := newOrigin(t, func(_ http.ResponseWriter, request *http.Request) { <-request.Context().Done() })
	err := DownloadSource(context.Background(), source.download(t, "/slow", 1<<20))
	wantFailure(t, err, protocol.FailureSourceMissing, true)
}

func TestDownloadTimesOutABodyThatStopsArriving(t *testing.T) {
	shorten(t, &IdleTimeout, 50*time.Millisecond)
	source := newOrigin(t, func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Length", "100000")
		_, _ = response.Write(pattern(1000))
		response.(http.Flusher).Flush()
		<-request.Context().Done()
	})
	err := DownloadSource(context.Background(), source.download(t, "/stalled", 1<<20))
	wantFailure(t, err, protocol.FailureSourceMissing, true)
}

func TestDownloadAbandonsATrickleBelowTheThroughputFloor(t *testing.T) {
	shorten(t, &IdleTimeout, 100*time.Millisecond)
	shorten(t, &MinBytesPerSecond, 1<<20)
	source := newOrigin(t, func(response http.ResponseWriter, request *http.Request) {
		// Never idle for long, but far too slow: one byte every 20 ms.
		for request.Context().Err() == nil {
			_, _ = response.Write([]byte{1})
			response.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	})
	started := time.Now()
	err := DownloadSource(context.Background(), source.download(t, "/trickle", 1<<20))
	wantFailure(t, err, protocol.FailureSourceMissing, true)
	if time.Since(started) > 5*time.Second {
		t.Fatal("the trickle was tolerated")
	}
}

func TestDownloadStopsWithTheAttemptsOwnCause(t *testing.T) {
	abandoned := errors.New("attempt abandoned")
	ctx, abort := context.WithCancelCause(context.Background())
	source := newOrigin(t, func(_ http.ResponseWriter, request *http.Request) {
		abort(abandoned)
		<-request.Context().Done()
	})
	err := DownloadSource(ctx, source.download(t, "/video.mp4", 1<<20))
	if !errors.Is(err, abandoned) {
		t.Fatalf("got %v", err)
	}
}

func TestOpenRangeSourceProbesOneByteAndServesARangeCapableOriginThroughAProxy(t *testing.T) {
	source := newOrigin(t, serveRanges(pattern(5000)))
	opened, err := OpenRangeSource(context.Background(), source.download(t, "/video.mp4", 1<<20))
	if err != nil || opened.Proxy == nil {
		t.Fatalf("got %+v, %v", opened, err)
	}
	defer opened.Proxy.Close()

	probe := source.seen()[0]
	if len(source.seen()) != 1 || probe.Header.Get("Range") != "bytes=0-0" || probe.Header.Get("Accept-Encoding") != "identity" {
		t.Fatalf("probe sent Range %q, Accept-Encoding %q", probe.Header.Get("Range"), probe.Header.Get("Accept-Encoding"))
	}
}

func TestOpenRangeSourceDownloadsTheProbesAnswerWhenTheOriginIgnoresRange(t *testing.T) {
	content := pattern(5000)
	source := newOrigin(t, func(response http.ResponseWriter, _ *http.Request) { _, _ = response.Write(content) })
	download := source.download(t, "/video.mp4", 1<<20)
	opened, err := OpenRangeSource(context.Background(), download)
	if err != nil || opened.Proxy != nil {
		t.Fatalf("got %+v, %v", opened, err)
	}

	saved, _ := os.ReadFile(download.Destination)
	if !bytes.Equal(saved, content) || len(source.seen()) != 1 {
		t.Fatalf("saved %d bytes in %d requests", len(saved), len(source.seen()))
	}
}

func TestOpenRangeSourceReadsWholeWhatItCannotAddressByOffset(t *testing.T) {
	answers := map[string]func(http.ResponseWriter){
		"an empty source": func(response http.ResponseWriter) {
			response.Header().Set("Content-Range", "bytes */0")
			response.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		},
		"an unknown total": func(response http.ResponseWriter) {
			response.Header().Set("Content-Range", "bytes 0-0/*")
			response.WriteHeader(http.StatusPartialContent)
			_, _ = response.Write([]byte{1})
		},
		"a re-encoded body": func(response http.ResponseWriter) {
			response.Header().Set("Content-Range", "bytes 0-0/5")
			response.Header().Set("Content-Encoding", "br")
			response.WriteHeader(http.StatusPartialContent)
			_, _ = response.Write([]byte{1})
		},
	}
	for name, answer := range answers {
		source := newOrigin(t, func(response http.ResponseWriter, request *http.Request) {
			if request.Header.Get("Range") != "" {
				answer(response)

				return
			}
			_, _ = response.Write([]byte("whole"))
		})
		download := source.download(t, "/video.mp4", 1<<20)
		opened, err := OpenRangeSource(context.Background(), download)
		saved, _ := os.ReadFile(download.Destination)
		if err != nil || opened.Proxy != nil || string(saved) != "whole" {
			t.Errorf("%s: got %+v, %v, saved %q", name, opened, err, saved)
		}
	}
}

func TestOpenRangeSourceTakesTheSizeLimitFromContentRangeAsATerminalFailure(t *testing.T) {
	source := newOrigin(t, serveRanges(pattern(5000)))
	_, err := OpenRangeSource(context.Background(), source.download(t, "/video.mp4", 4999))
	wantFailure(t, err, protocol.FailureSourceTooLarge, false)
	if len(source.seen()) != 1 {
		t.Fatalf("made %d requests, want only the probe", len(source.seen()))
	}
}

func TestOpenRangeSourceRejectsAProbeRedirectedOffTheAllowlist(t *testing.T) {
	elsewhere := newOrigin(t, serveRanges(pattern(10)))
	source := newOrigin(t, func(response http.ResponseWriter, request *http.Request) {
		http.Redirect(response, request, elsewhere.URL+"/internal", http.StatusFound)
	})
	_, err := OpenRangeSource(context.Background(), source.download(t, "/video.mp4", 1<<20))
	wantFailure(t, err, protocol.FailureSourceMissing, false)
	if len(elsewhere.seen()) != 0 {
		t.Fatal("the redirect target was fetched")
	}
}

// get sends one request to the proxy and returns the response with its whole body.
func get(t *testing.T, proxy *Proxy, method string, url string, byteRange string) (*http.Response, []byte, error) {
	t.Helper()
	request, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if byteRange != "" {
		request.Header.Set("Range", byteRange)
	}

	response, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)

	return response, body, err
}

func openProxy(t *testing.T, ctx context.Context, source *origin, maxBytes int64) *Proxy {
	t.Helper()
	opened, err := OpenRangeSource(ctx, source.download(t, "/video.mp4", maxBytes))
	if err != nil || opened.Proxy == nil {
		t.Fatalf("got %+v, %v", opened, err)
	}
	t.Cleanup(opened.Proxy.Close)

	return opened.Proxy
}
