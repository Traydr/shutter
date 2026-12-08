// Package source reads a Preview Job's source from its origin: whole, to a
// file, or by byte range through a loopback proxy for ffmpeg. Every request and
// every redirect hop is checked against the Space's allowed origins.
package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"shutter/executor/internal/protocol"
)

// Timing and size bounds. They are variables only so tests can shorten them.
var (
	// IdleTimeout is the longest an origin may keep a request waiting for
	// response headers or for the next body bytes.
	IdleTimeout = 30 * time.Second
	// MinBytesPerSecond is the slowest average transfer a source read may
	// sustain once IdleTimeout of waiting is spent, so a 512 MiB video may take
	// 30 s + 512 s. Only time spent waiting on the origin counts; a consumer
	// applying backpressure never trips it.
	MinBytesPerSecond int64 = 1024 * 1024
)

// MaxRedirects is how many redirects one source request may follow.
const MaxRedirects = 2

// Request is a Preview Job source and the limits on reading it.
type Request struct {
	Locator        string
	AllowedOrigins []protocol.SourceOriginRule
	// Client sends the origin requests. Redirects are always followed here, hop
	// by hop, whatever its CheckRedirect says.
	Client          *http.Client
	MaxBytes        int64
	TooLargeMessage string
}

// Download is a Request for the whole source, written to Destination.
type Download struct {
	Request
	Destination string
}

func temporaryFailure() *protocol.ProcessingFailure {
	return protocol.Retryable(protocol.FailureSourceMissing, "temporary source failure")
}

func unavailable(status int) *protocol.ProcessingFailure {
	if status == http.StatusNotFound || status == http.StatusGone {
		return protocol.Terminal(protocol.FailureSourceMissing, "source missing")
	}

	return temporaryFailure()
}

func allowlistedURL(locator string, rules []protocol.SourceOriginRule) (*url.URL, error) {
	target, err := protocol.ValidateSourceLocator(locator, rules)
	if err != nil {
		return nil, protocol.Terminal(protocol.FailureSourceMissing, "source locator is not allowlisted")
	}

	return target, nil
}

// deadline bounds one source read: a download, or one read the proxy forwards,
// across all its windows. Waiting IdleTimeout for headers or body bytes, or
// falling below the throughput floor, aborts it as a retryable timeout; the
// parent context aborts it with the parent's cause.
type deadline struct {
	ctx    context.Context
	cancel context.CancelCauseFunc

	mu          sync.Mutex
	idle        *time.Timer
	waitStarted time.Time
	waited      time.Duration
	bytes       int64
	expiry      *protocol.ProcessingFailure
}

func newDeadline(parent context.Context) *deadline {
	ctx, cancel := context.WithCancelCause(parent)

	return &deadline{ctx: ctx, cancel: cancel}
}

// expired is set once the origin was too slow; what any resulting abort stands for.
func (d *deadline) expired() *protocol.ProcessingFailure {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.expiry
}

func (d *deadline) waiting() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopLocked()
	d.waitStarted = time.Now()
	d.idle = time.AfterFunc(IdleTimeout, func() { d.expire() })
}

func (d *deadline) received(bytes int) error {
	d.mu.Lock()
	d.stopLocked()
	d.waited += time.Since(d.waitStarted)
	d.bytes += int64(bytes)
	allowed := IdleTimeout + time.Duration(float64(d.bytes)/float64(MinBytesPerSecond)*float64(time.Second))
	slow := d.waited > allowed
	d.mu.Unlock()
	if slow {
		return d.expire()
	}

	return nil
}

// stop ends the read without a failure: whoever wanted the bytes has gone, or has them all.
func (d *deadline) stop() {
	d.mu.Lock()
	d.stopLocked()
	d.mu.Unlock()
	d.cancel(context.Canceled)
}

func (d *deadline) stopLocked() {
	if d.idle != nil {
		d.idle.Stop()
		d.idle = nil
	}
}

func (d *deadline) expire() *protocol.ProcessingFailure {
	d.mu.Lock()
	if d.expiry == nil {
		d.expiry = protocol.Retryable(protocol.FailureSourceMissing, "source request timed out")
	}
	expiry := d.expiry
	d.mu.Unlock()
	d.cancel(expiry)

	return expiry
}

// failure maps an error from a request made under the deadline: an abort is
// reported as whatever caused it, anything else as it is.
func (d *deadline) failure(err error) error {
	if d.ctx.Err() != nil {
		return context.Cause(d.ctx)
	}

	return err
}

type byteSpan struct {
	start int64
	end   int64
}

func (span byteSpan) length() int64 { return span.end - span.start + 1 }

// sourceFetch is one source request: where it goes, the deadline it runs under,
// and what it asks for.
type sourceFetch struct {
	target   *url.URL
	deadline *deadline
	// byteRange asks for these bytes, in the stored encoding: offsets mean nothing in any other.
	byteRange *byteSpan
	// beforeRequest runs before every request, redirect hops included, and
	// returns an error to stop it being sent.
	beforeRequest func() error
}

type fetched struct {
	response *http.Response
	// target is the URL that answered, after allowlisted redirects.
	target *url.URL
}

func redirectsOff(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// fetchSource fetches a source, following at most MaxRedirects redirects and
// re-checking the allowlist on every hop.
func fetchSource(request Request, fetch sourceFetch) (fetched, error) {
	client := *request.Client
	client.CheckRedirect = redirectsOff
	current := fetch.target
	for redirects := 0; ; redirects++ {
		outgoing, err := http.NewRequestWithContext(fetch.deadline.ctx, http.MethodGet, current.String(), nil)
		if err != nil {
			return fetched{}, err
		}
		if fetch.byteRange != nil {
			outgoing.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", fetch.byteRange.start, fetch.byteRange.end))
			outgoing.Header.Set("Accept-Encoding", "identity")
		}

		if fetch.beforeRequest != nil {
			if err := fetch.beforeRequest(); err != nil {
				return fetched{}, err
			}
		}

		fetch.deadline.waiting()
		response, err := client.Do(outgoing)
		if err != nil {
			return fetched{}, fetch.deadline.failure(err)
		}
		if err := fetch.deadline.received(0); err != nil {
			response.Body.Close()

			return fetched{}, err
		}
		if response.StatusCode < 300 || response.StatusCode >= 400 {
			return fetched{response: response, target: current}, nil
		}

		response.Body.Close()
		location := response.Header.Get("Location")
		if location == "" || redirects == MaxRedirects {
			return fetched{}, protocol.Terminal(protocol.FailureSourceMissing, "redirect rejected")
		}

		next, err := protocol.ResolveRedirect(current, location, request.AllowedOrigins)
		if err != nil {
			return fetched{}, protocol.Terminal(protocol.FailureSourceMissing, "source locator is not allowlisted")
		}
		current = next
	}
}

// sourceReader reads a response body under the deadline and the byte limit.
type sourceReader struct {
	body     io.Reader
	deadline *deadline
	request  Request
	bytes    int64
}

func (reader *sourceReader) Read(buffer []byte) (int, error) {
	reader.deadline.waiting()
	count, err := reader.body.Read(buffer)
	slow := reader.deadline.received(count)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, reader.deadline.failure(err)
	}
	if slow != nil {
		return 0, slow
	}

	reader.bytes += int64(count)
	if reader.bytes > reader.request.MaxBytes {
		return 0, protocol.Terminal(protocol.FailureSourceTooLarge, reader.request.TooLargeMessage)
	}

	return count, err
}

func saveSource(response *http.Response, download Download, limit *deadline) error {
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return unavailable(response.StatusCode)
	}

	if length, err := strconv.ParseInt(response.Header.Get("Content-Length"), 10, 64); err == nil && length > download.MaxBytes {
		return protocol.Terminal(protocol.FailureSourceTooLarge, download.TooLargeMessage)
	}

	file, err := os.Create(download.Destination)
	if err != nil {
		return err
	}

	_, err = io.Copy(file, &sourceReader{body: response.Body, deadline: limit, request: download.Request})
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}

	return err
}

// DownloadSource downloads a whole source to Destination.
func DownloadSource(ctx context.Context, download Download) error {
	target, err := allowlistedURL(download.Locator, download.AllowedOrigins)
	if err != nil {
		return err
	}

	limit := newDeadline(ctx)
	defer limit.stop()
	answer, err := fetchSource(download.Request, sourceFetch{target: target, deadline: limit})
	if err != nil {
		return err
	}

	return saveSource(answer.response, download, limit)
}

type contentRange struct {
	byteSpan
	total int64
}

var contentRangePattern = regexp.MustCompile(`^bytes (\d{1,15})-(\d{1,15})/(\d{1,15})$`)

// parseContentRange parses `Content-Range: bytes start-end/total`; an unknown
// total or any other form is unusable.
func parseContentRange(header string) (contentRange, bool) {
	match := contentRangePattern.FindStringSubmatch(header)
	if match == nil {
		return contentRange{}, false
	}

	start, _ := strconv.ParseInt(match[1], 10, 64)
	end, _ := strconv.ParseInt(match[2], 10, 64)
	total, _ := strconv.ParseInt(match[3], 10, 64)

	return contentRange{byteSpan: byteSpan{start: start, end: end}, total: total}, start <= end && end < total
}

// encoded reports a body in anything but its stored bytes: only an absent or
// lone `identity` coding is not.
func encoded(response *http.Response) bool {
	encodings := response.Header.Values("Content-Encoding")
	if len(encodings) == 0 {
		return false
	}

	return !strings.EqualFold(strings.TrimSpace(strings.Join(encodings, ", ")), "identity")
}

// RangeSource is how a source was opened for ffmpeg: through Proxy, or, when
// Proxy is nil, downloaded whole to the Destination.
type RangeSource struct {
	Proxy *Proxy
}

// OpenRangeSource opens a source for ffmpeg. One `Range: bytes=0-0` probe learns
// the size from Content-Range, so the size limit stays terminal; an origin that
// honors ranges is then served through a loopback Proxy. An origin that ignores
// Range answers the probe with the whole body, which is downloaded to Destination.
func OpenRangeSource(ctx context.Context, download Download) (RangeSource, error) {
	target, err := allowlistedURL(download.Locator, download.AllowedOrigins)
	if err != nil {
		return RangeSource{}, err
	}

	limit := newDeadline(ctx)
	probe, err := fetchSource(download.Request, sourceFetch{
		target:    target,
		deadline:  limit,
		byteRange: &byteSpan{start: 0, end: 0},
	})
	if err != nil {
		limit.stop()

		return RangeSource{}, err
	}

	status := probe.response.StatusCode
	if status != http.StatusPartialContent && status != http.StatusRequestedRangeNotSatisfiable {
		err := saveSource(probe.response, download, limit)
		limit.stop()

		return RangeSource{}, err
	}

	probe.response.Body.Close()
	limit.stop()
	span, usable := parseContentRange(probe.response.Header.Get("Content-Range"))
	if status == http.StatusRequestedRangeNotSatisfiable || !usable || encoded(probe.response) {
		// An empty source, an unknown total, or a re-encoded body: offsets are unusable, so read it whole.
		return RangeSource{}, DownloadSource(ctx, download)
	}

	if span.total > download.MaxBytes {
		return RangeSource{}, protocol.Terminal(protocol.FailureSourceTooLarge, download.TooLargeMessage)
	}

	proxy, err := listenProxy(ctx, download.Request, probe.target, span.total)
	if err != nil {
		return RangeSource{}, err
	}

	return RangeSource{Proxy: proxy}, nil
}
