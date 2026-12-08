package source

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	"shutter/executor/internal/protocol"
)

const (
	// ProxyMaxConcurrentRequests is the most reads the proxy serves at once;
	// ffmpeg needs one, two while it seeks.
	ProxyMaxConcurrentRequests = 4
	// ProxyMaxRequests is the most requests one job's proxy makes of the origin,
	// each window and redirect hop counted, before a local copy becomes the
	// cheaper route.
	ProxyMaxRequests = 256
	// ProxyBudgetSlackBytes is what the proxy may ask of the origin beyond one
	// copy of the source: the windows seeks abandon.
	ProxyBudgetSlackBytes = 16 * 1024 * 1024
	// ProxyFirstWindowBytes is the first window of every read the proxy
	// forwards; a demuxer's header and seek reads mostly fit.
	ProxyFirstWindowBytes = 256 * 1024
	// ProxyMaxWindowBytes caps a window; each further window of a read doubles up to it.
	ProxyMaxWindowBytes = 4 * 1024 * 1024

	proxyHeaderTimeout  = 10 * time.Second
	proxyMaxHeaderBytes = 16 * 1024
)

// ProxyMaxSilence is the longest the proxy can leave a reader without a byte
// while it waits on the origin: a window's request and each of its redirect
// hops, then its first body bytes, each up to IdleTimeout. By then the proxy has
// settled the problem itself, so a reader's own timeout must be longer.
func ProxyMaxSilence() time.Duration { return (MaxRedirects + 2) * IdleTimeout }

// ProxyOutcome is why the proxy stopped serving. A Failure is final for the
// attempt; without one the outcome is a fallback: the proxy can no longer vouch
// for what ffmpeg read (the origin stopped honoring ranges, a budget ran out, or
// ffmpeg gave up on a read), and a full download should replace it.
type ProxyOutcome struct {
	Failure *protocol.ProcessingFailure
}

var errProxyStopped = errors.New("source proxy stopped")

// Proxy serves one source to ffmpeg over loopback HTTP so it fetches only the
// byte ranges it reads. ffmpeg never sees the origin: the proxy forwards each
// Range request itself, in windows, so every redirect hop is allowlisted here,
// and it answers only GETs for its random path on 127.0.0.1. Each window is
// charged before it is requested, so the origin is asked for at most one copy
// of the source plus ProxyBudgetSlackBytes, in at most ProxyMaxRequests
// requests. The proxy stops at the first problem, recording it in Outcome for
// the caller to act on.
type Proxy struct {
	// URL is the loopback URL ffmpeg reads; it has no file extension to steer demuxer probing.
	URL string

	server   *http.Server
	served   chan struct{}
	request  Request
	origin   *url.URL
	size     int64
	host     string
	pathHash [sha256.Size]byte
	budget   int64
	attempt  context.Context
	ctx      context.Context
	cancel   context.CancelCauseFunc

	mu sync.Mutex
	// charged is the bytes asked of the origin, each window counted in full before it is requested.
	charged int64
	// requests is the requests made of the origin, redirect hops included.
	requests int
	active   int
	idle     []chan struct{}
	outcome  *ProxyOutcome
	closed   bool
}

// limitedListener accepts at most a fixed number of connections at once.
type limitedListener struct {
	net.Listener
	slots chan struct{}
}

type limitedConn struct {
	net.Conn
	release func()
}

func (listener *limitedListener) Accept() (net.Conn, error) {
	listener.slots <- struct{}{}
	conn, err := listener.Listener.Accept()
	if err != nil {
		<-listener.slots

		return nil, err
	}

	var once sync.Once

	return &limitedConn{Conn: conn, release: func() { once.Do(func() { <-listener.slots }) }}, nil
}

func (conn *limitedConn) Close() error {
	err := conn.Conn.Close()
	conn.release()

	return err
}

// listenProxy starts a proxy for origin, an allowlisted URL whose representation is size bytes.
func listenProxy(attempt context.Context, request Request, origin *url.URL, size int64) (*Proxy, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("source proxy did not bind a TCP port: %w", err)
	}

	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		listener.Close()

		return nil, err
	}

	token := base64.RawURLEncoding.EncodeToString(secret)
	host := listener.Addr().String()
	ctx, cancel := context.WithCancelCause(attempt)
	proxy := &Proxy{
		URL:      "http://" + host + "/" + token,
		served:   make(chan struct{}),
		request:  request,
		origin:   origin,
		size:     size,
		host:     host,
		pathHash: sha256.Sum256([]byte("/" + token)),
		budget:   size + ProxyBudgetSlackBytes,
		attempt:  attempt,
		ctx:      ctx,
		cancel:   cancel,
	}
	proxy.server = &http.Server{
		Handler:           http.HandlerFunc(proxy.handle),
		ReadHeaderTimeout: proxyHeaderTimeout,
		MaxHeaderBytes:    proxyMaxHeaderBytes,
		// The server's own errors would carry request details; nothing here is worth logging.
		ErrorLog: log.New(io.Discard, "", 0),
	}

	limited := &limitedListener{
		Listener: listener,
		slots:    make(chan struct{}, 4*ProxyMaxConcurrentRequests),
	}
	go func() {
		defer close(proxy.served)
		_ = proxy.server.Serve(limited)
	}()

	return proxy, nil
}

// Outcome is the first problem the proxy met, or nil while it has met none.
func (proxy *Proxy) Outcome() *ProxyOutcome {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()

	return proxy.outcome
}

// Idle returns once no read is in progress. After ffmpeg exits, that is once the
// proxy has seen it leave every read, so Outcome covers all of them.
func (proxy *Proxy) Idle() {
	proxy.mu.Lock()
	if proxy.active == 0 {
		proxy.mu.Unlock()

		return
	}

	waiter := make(chan struct{})
	proxy.idle = append(proxy.idle, waiter)
	proxy.mu.Unlock()
	<-waiter
}

// Close stops serving: aborts upstream requests and drops ffmpeg's connections.
func (proxy *Proxy) Close() {
	proxy.mu.Lock()
	if proxy.closed {
		proxy.mu.Unlock()

		return
	}
	proxy.closed = true
	proxy.mu.Unlock()

	proxy.cancel(errProxyStopped)
	_ = proxy.server.Close()
	<-proxy.served
}

// settle records the first problem and aborts every upstream request; later ones change nothing.
func (proxy *Proxy) settle(outcome ProxyOutcome) {
	proxy.mu.Lock()
	if proxy.outcome != nil {
		proxy.mu.Unlock()

		return
	}
	proxy.outcome = &outcome
	proxy.mu.Unlock()
	proxy.cancel(errProxyStopped)
}

// stopped reports that the proxy was closed or the attempt abandoned: what
// fails from now on says nothing about the source.
func (proxy *Proxy) stopped() bool {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()

	return proxy.closed || proxy.attempt.Err() != nil
}

func (proxy *Proxy) authorized(request *http.Request) bool {
	path := sha256.Sum256([]byte(request.RequestURI))

	return request.Host == proxy.host && subtle.ConstantTimeCompare(path[:], proxy.pathHash[:]) == 1
}

type servedRange struct {
	span    byteSpan
	partial bool
}

var requestedRangePattern = regexp.MustCompile(`^bytes=(\d{1,15})-(\d{0,15})$`)

// parseRequestedRange accepts no header or one `bytes=start-[end]` range, the forms ffmpeg sends.
func parseRequestedRange(headers []string, size int64) (servedRange, bool) {
	if len(headers) == 0 {
		return servedRange{span: byteSpan{start: 0, end: size - 1}}, true
	}

	match := requestedRangePattern.FindStringSubmatch(headers[0])
	if len(headers) > 1 || match == nil {
		return servedRange{}, false
	}

	start, _ := strconv.ParseInt(match[1], 10, 64)
	end := size - 1
	if match[2] != "" {
		last, _ := strconv.ParseInt(match[2], 10, 64)
		end = min(last, size-1)
	}

	return servedRange{span: byteSpan{start: start, end: end}, partial: true}, start <= end
}

// firstWindow is the first window of a read: ProxyFirstWindowBytes, or the whole read when it is shorter.
func firstWindow(span byteSpan) byteSpan {
	return byteSpan{start: span.start, end: min(span.end, span.start+ProxyFirstWindowBytes-1)}
}

// nextWindow is the window after previous, twice its length up to
// ProxyMaxWindowBytes; ok is false once the read is covered.
func nextWindow(span, previous byteSpan) (window byteSpan, ok bool) {
	if previous.end == span.end {
		return byteSpan{}, false
	}

	length := min(2*previous.length(), ProxyMaxWindowBytes)

	return byteSpan{start: previous.end + 1, end: min(span.end, previous.end+length)}, true
}

func (proxy *Proxy) handle(response http.ResponseWriter, request *http.Request) {
	if !proxy.authorized(request) {
		response.WriteHeader(http.StatusNotFound)

		return
	}

	if request.Method != http.MethodGet {
		response.Header().Set("Allow", http.MethodGet)
		response.WriteHeader(http.StatusMethodNotAllowed)

		return
	}

	proxy.mu.Lock()
	if proxy.closed || proxy.outcome != nil {
		proxy.mu.Unlock()
		response.WriteHeader(http.StatusServiceUnavailable)

		return
	}

	// More reads at once than a seeking ffmpeg opens: it is not reading the way the proxy assumes.
	if proxy.active >= ProxyMaxConcurrentRequests {
		proxy.mu.Unlock()
		proxy.settle(ProxyOutcome{})
		response.WriteHeader(http.StatusServiceUnavailable)

		return
	}

	served, satisfiable := parseRequestedRange(request.Header.Values("Range"), proxy.size)
	if !satisfiable {
		proxy.mu.Unlock()
		response.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", proxy.size))
		response.WriteHeader(http.StatusRequestedRangeNotSatisfiable)

		return
	}

	proxy.active++
	proxy.mu.Unlock()
	defer func() {
		proxy.mu.Lock()
		proxy.active--
		var waiters []chan struct{}
		if proxy.active == 0 {
			waiters, proxy.idle = proxy.idle, nil
		}
		proxy.mu.Unlock()
		for _, waiter := range waiters {
			close(waiter)
		}
	}()

	proxy.forward(served, response, request)
}

// verdict checks an upstream answer to a window; anything but the exact span stops the proxy.
func (proxy *Proxy) verdict(upstream *http.Response, window byteSpan) *ProxyOutcome {
	switch upstream.StatusCode {
	case http.StatusPartialContent:
		answered, usable := parseContentRange(upstream.Header.Get("Content-Range"))
		exact := usable && answered.start == window.start && answered.end == window.end &&
			answered.total == proxy.size && !encoded(upstream)
		if exact {
			return nil
		}

		return &ProxyOutcome{}
	case http.StatusOK, http.StatusRequestedRangeNotSatisfiable:
		return &ProxyOutcome{}
	}

	return &ProxyOutcome{Failure: unavailable(upstream.StatusCode)}
}

// countRequest counts one origin request; past ProxyMaxRequests, or once the
// proxy has settled, it is not sent.
func (proxy *Proxy) countRequest() error {
	proxy.mu.Lock()
	proxy.requests++
	exhausted := proxy.requests > ProxyMaxRequests
	proxy.mu.Unlock()
	if exhausted {
		proxy.settle(ProxyOutcome{})
	}
	if proxy.ctx.Err() != nil {
		return context.Cause(proxy.ctx)
	}

	return nil
}

// fetchWindow requests one window, charging its full length to the byte budget
// first, and returns its body once the origin answered with exactly that span.
// Any other answer settles the proxy and fails.
func (proxy *Proxy) fetchWindow(window byteSpan, limit *deadline) (io.ReadCloser, error) {
	proxy.mu.Lock()
	proxy.charged += window.length()
	overdrawn := proxy.charged > proxy.budget
	proxy.mu.Unlock()
	if overdrawn {
		proxy.settle(ProxyOutcome{})
	}
	if proxy.ctx.Err() != nil {
		return nil, context.Cause(proxy.ctx)
	}

	upstream, err := fetchSource(proxy.request, sourceFetch{
		target:        proxy.origin,
		deadline:      limit,
		byteRange:     &window,
		beforeRequest: proxy.countRequest,
	})
	if err != nil {
		return nil, err
	}

	if rejected := proxy.verdict(upstream.response, window); rejected != nil {
		upstream.response.Body.Close()
		// Settling aborts every upstream request, and the read stops here.
		proxy.settle(*rejected)

		return nil, errProxyStopped
	}

	return upstream.response.Body, nil
}

func (proxy *Proxy) answer(served servedRange, response http.ResponseWriter) {
	headers := response.Header()
	headers.Set("Content-Type", "application/octet-stream")
	headers.Set("Content-Length", strconv.FormatInt(served.span.length(), 10))
	headers.Set("Accept-Ranges", "bytes")
	if served.partial {
		headers.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", served.span.start, served.span.end, proxy.size))
		response.WriteHeader(http.StatusPartialContent)

		return
	}

	response.WriteHeader(http.StatusOK)
}

// read is the state of one forwarded read that its handler and the
// client-disconnect callback share.
type read struct {
	mu         sync.Mutex
	answered   bool
	clientGone bool
	finished   bool
}

func (state *read) gone() bool {
	state.mu.Lock()
	defer state.mu.Unlock()

	return state.clientGone
}

// forward answers one ffmpeg read as a single response, pulling it from the
// origin in windows: ProxyFirstWindowBytes first, then each twice the last, up
// to ProxyMaxWindowBytes. A short read costs one small request and a long one
// few; the next window is requested only once ffmpeg has been sent the last and
// is still connected.
func (proxy *Proxy) forward(served servedRange, response http.ResponseWriter, request *http.Request) {
	limit := newDeadline(proxy.ctx)
	defer limit.stop()
	state := &read{}
	// The request context ends when ffmpeg disconnects, and also when this handler returns.
	stopWatching := context.AfterFunc(request.Context(), func() {
		state.mu.Lock()
		if state.finished {
			state.mu.Unlock()

			return
		}
		state.clientGone = true
		answered := state.answered
		state.mu.Unlock()
		limit.stop()
		// ffmpeg reads one request at a time and abandons one still unanswered only when its own
		// read timeout fires, so whatever it decodes next cannot be trusted.
		if !answered && !proxy.stopped() {
			proxy.settle(ProxyOutcome{})
		}
	})
	defer func() {
		state.mu.Lock()
		state.finished = true
		state.mu.Unlock()
		stopWatching()
	}()

	err := proxy.stream(served, response, limit, state)
	if err == nil {
		return
	}

	// A settled proxy keeps its first problem; ffmpeg leaving was handled when it left.
	if !errors.Is(err, errClientGone) && !state.gone() && !proxy.stopped() {
		failure := limit.expired()
		if failure == nil && !errors.As(err, &failure) {
			failure = temporaryFailure()
		}
		proxy.settle(ProxyOutcome{Failure: failure})
	}

	// Drops the connection, so ffmpeg sees a failed read, never a short body that looks complete.
	panic(http.ErrAbortHandler)
}

var errClientGone = errors.New("reader disconnected")

func (proxy *Proxy) stream(served servedRange, response http.ResponseWriter, limit *deadline, state *read) error {
	buffer := make([]byte, 64*1024)
	flusher := http.NewResponseController(response)
	for window, more := firstWindow(served.span), true; more; window, more = nextWindow(served.span, window) {
		if state.gone() {
			return errClientGone
		}

		body, err := proxy.fetchWindow(window, limit)
		if err != nil {
			return err
		}

		state.mu.Lock()
		if !state.answered {
			proxy.answer(served, response)
			state.answered = true
		}
		state.mu.Unlock()

		sent, err := proxy.copyWindow(response, body, window, limit, buffer, state)
		body.Close()
		if err != nil {
			return err
		}
		if sent != window.length() {
			return temporaryFailure()
		}
		if err := flusher.Flush(); err != nil {
			return errClientGone
		}
	}

	return nil
}

func (proxy *Proxy) copyWindow(
	response http.ResponseWriter,
	body io.Reader,
	window byteSpan,
	limit *deadline,
	buffer []byte,
	state *read,
) (int64, error) {
	reader := &sourceReader{body: body, deadline: limit, request: proxy.request}
	var sent int64
	for {
		count, err := reader.Read(buffer)
		if count > 0 {
			sent += int64(count)
			if sent > window.length() {
				proxy.settle(ProxyOutcome{})

				return sent, errProxyStopped
			}
			if _, writeErr := response.Write(buffer[:count]); writeErr != nil || state.gone() {
				return sent, errClientGone
			}
		}
		if errors.Is(err, io.EOF) {
			return sent, nil
		}
		if err != nil {
			return sent, err
		}
	}
}
