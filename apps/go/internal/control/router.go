package control

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

// Handler serves one request. It answers an expected failure with a Response
// and returns an error only for a fault.
type Handler func(request *Request) (Response, error)

// anyMethod marks a route that serves every method.
const anyMethod = "*"

type segment struct {
	// parameter is the name of a `:name` segment; "" for a literal one.
	parameter string
	literal   string
}

type route struct {
	method   string
	template string
	segments []segment
	handler  Handler
}

func parseTemplate(template string) []segment {
	if !strings.HasPrefix(template, "/") {
		panic("control: a route template must start with /: " + template)
	}

	parts := strings.Split(template[1:], "/")
	segments := make([]segment, len(parts))
	for index, part := range parts {
		if name, isParameter := strings.CutPrefix(part, ":"); isParameter {
			segments[index] = segment{parameter: name}
		} else {
			segments[index] = segment{literal: part}
		}
	}

	return segments
}

// match reports the route's parameters, undecoded, for a path it serves. A
// parameter takes one whole, non-empty segment; nothing matches a trailing slash.
func (candidate route) match(method string, parts []string) (map[string]string, bool) {
	if candidate.method != anyMethod && candidate.method != method {
		return nil, false
	}
	if len(parts) != len(candidate.segments) {
		return nil, false
	}

	var parameters map[string]string
	for index, part := range candidate.segments {
		switch {
		case part.parameter == "":
			if parts[index] != part.literal {
				return nil, false
			}
		case parts[index] == "":
			return nil, false
		default:
			if parameters == nil {
				parameters = map[string]string{}
			}
			parameters[part.parameter] = parts[index]
		}
	}

	return parameters, true
}

type routes []route

func (table *routes) add(method string, template string, handler Handler) {
	*table = append(*table, route{method: method, template: template, segments: parseTemplate(template), handler: handler})
}

// find returns the first registered route that serves the request.
func (table routes) find(method string, parts []string) (route, map[string]string, bool) {
	for _, candidate := range table {
		if parameters, matched := candidate.match(method, parts); matched {
			return candidate, parameters, true
		}
	}

	return route{}, nil, false
}

// Router is Control's HTTP handler. Routes are matched the way the Node
// service's router matched them, so a request reaches the same route, with the
// same parameters, in either implementation.
type Router struct {
	logger telemetry.Logger
	routes routes
	groups []*Group
}

// NewRouter builds an empty router that logs to logger.
func NewRouter(logger telemetry.Logger) *Router {
	return &Router{logger: logger}
}

// Handle registers a handler for one method and route template, such as
// protocol.RoutePreviewJob. A GET route also serves HEAD, without the body.
// When two routes serve a request, the one registered first wins.
func (router *Router) Handle(method string, template string, handler Handler) {
	router.routes.add(method, template, handler)
}

// All registers a handler for every method of a route template.
func (router *Router) All(template string, handler Handler) {
	router.routes.add(anyMethod, template, handler)
}

// Group is the routes under one path prefix that share guards, a body limit,
// an error mapping, and the answer for a path under the prefix no route serves.
type Group struct {
	prefix   string
	routes   routes
	guards   []func(request *Request) (Response, bool)
	limit    int64
	tooLarge func(request *Request) Response
	mapError func(request *Request, err error) (Response, bool)
	fallback Handler
}

// Group opens a group for every path at or under prefix, such as "/v1/admin".
// A request under the prefix is served by the group alone.
func (router *Router) Group(prefix string) *Group {
	group := &Group{prefix: strings.TrimSuffix(prefix, "/")}
	router.groups = append(router.groups, group)

	return group
}

// Guard adds a check that runs, in the order added, before the body limit and
// before any handler or the fallback, for every request under the prefix. A
// guard that reports true ends the request with the response it returned.
func (group *Group) Guard(guard func(request *Request) (refusal Response, refused bool)) {
	group.guards = append(group.guards, guard)
}

// LimitBody refuses a request under the prefix whose body is longer than
// maxBytes with the response tooLarge builds, after the guards and whether or
// not the route reads a body. GET and HEAD bodies are ignored.
func (group *Group) LimitBody(maxBytes int64, tooLarge func(request *Request) Response) {
	group.limit = maxBytes
	group.tooLarge = tooLarge
}

// OnError maps an error a handler of the group returned to the response it
// stands for. An error it does not map is a fault, answered 500.
func (group *Group) OnError(mapError func(request *Request, err error) (Response, bool)) {
	group.mapError = mapError
}

// Handle registers a handler for one method and route template under the prefix.
func (group *Group) Handle(method string, template string, handler Handler) {
	group.routes.add(method, template, handler)
}

// Fallback serves a request under the prefix that no route of the group
// matches. Without one, such a request is answered like any unmatched one.
func (group *Group) Fallback(handler Handler) {
	group.fallback = handler
}

func (group *Group) covers(path string) bool {
	return path == group.prefix || strings.HasPrefix(path, group.prefix+"/")
}

func (group *Group) serve(request *Request, handler Handler) (Response, error) {
	for _, guard := range group.guards {
		if refusal, refused := guard(request); refused {
			return refusal, nil
		}
	}

	if group.tooLarge != nil && request.hasBody() {
		if request.HTTP.ContentLength > group.limit {
			return group.tooLarge(request), nil
		}
		if request.HTTP.ContentLength < 0 {
			// A body of undeclared length is read up to the limit before any
			// handler runs, so the answer does not depend on whether the route reads it.
			data, withinLimit, err := request.readBody(group.limit)
			if err != nil {
				return Response{}, err
			}
			if !withinLimit {
				return group.tooLarge(request), nil
			}
			request.buffered, request.hasBuffered = data, true
		}
	}

	if handler == nil {
		return notFound(), nil
	}

	response, err := handler(request)
	if err != nil && group.mapError != nil {
		if mapped, known := group.mapError(request, err); known {
			return mapped, nil
		}
	}

	return response, err
}

// newRequestID returns a random version 4 UUID.
func newRequestID() string {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		panic("control: no entropy for a request ID")
	}
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80

	text := hex.EncodeToString(id[:])

	return text[0:8] + "-" + text[8:12] + "-" + text[12:16] + "-" + text[16:20] + "-" + text[20:32]
}

// loggedTemplate is the route name an event may carry: an allowlisted template
// or the unmatched marker, never anything derived from the request.
func loggedTemplate(template string) string {
	if protocol.IsControlRoute(template) {
		return template
	}

	return protocol.UnmatchedRoute
}

// dispatch finds and runs the handler for a request.
func (router *Router) dispatch(request *Request, method string, path string) (Response, error) {
	parts := strings.Split(path[1:], "/")

	for _, group := range router.groups {
		if !group.covers(path) {
			continue
		}

		handler := group.fallback
		if matched, parameters, found := group.routes.find(method, parts); found {
			router.bind(request, matched, parameters)
			handler = matched.handler
		}

		return group.serve(request, handler)
	}

	matched, parameters, found := router.routes.find(method, parts)
	if !found {
		return notFound(), nil
	}
	router.bind(request, matched, parameters)

	return matched.handler(request)
}

func (router *Router) bind(request *Request, matched route, parameters map[string]string) {
	request.Route = loggedTemplate(matched.template)
	request.parameters = make(map[string]string, len(parameters))
	for name, value := range parameters {
		request.parameters[name] = decodeParameter(value)
	}
}

func (router *Router) fail(request *Request, errorType string) Response {
	router.logger.Emit(telemetry.Error, protocol.Event{
		Event:     "control.service.failed",
		RequestID: request.ID,
		HTTPRoute: request.Route,
		Outcome:   "failed",
		ErrorType: errorType,
	})

	return internalError()
}

// run dispatches a request and turns a fault, of any kind, into the generic 500.
func (router *Router) run(request *Request, method string, path string) (response Response) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			closeStream(response)
			response = router.fail(request, ErrorTypePanic)
		}
	}()

	answered, err := router.dispatch(request, method, path)
	if err == nil && answered.fault != nil {
		err = answered.fault
	}
	if err == nil && (answered.Status < 100 || answered.Status > 599) {
		err = fmt.Errorf("control: a handler answered with status %d", answered.Status)
	}
	if err != nil {
		closeStream(answered)

		return router.fail(request, ErrorType(err))
	}

	return answered
}

func closeStream(response Response) {
	if response.Stream != nil {
		_ = response.Stream.Close()
	}
}

// nodeMethods are the request methods Node's HTTP parser reads (its
// `http.METHODS`). It refused any other, a lowercase one included, before the
// service saw the request.
var nodeMethods = func() map[string]struct{} {
	methods := map[string]struct{}{}
	for _, method := range strings.Fields(`ACL BIND CHECKOUT CONNECT COPY DELETE GET HEAD LINK LOCK
		M-SEARCH MERGE MKACTIVITY MKCALENDAR MKCOL MOVE NOTIFY OPTIONS PATCH POST PROPFIND PROPPATCH
		PURGE PUT QUERY REBIND REPORT SEARCH SOURCE SUBSCRIBE TRACE UNBIND UNLINK UNLOCK UNSUBSCRIBE`) {
		methods[method] = struct{}{}
	}

	return methods
}()

// ServeHTTP serves one request: it issues the request ID, runs the matched
// route, writes the response, and records the request in one event.
func (router *Router) ServeHTTP(writer http.ResponseWriter, raw *http.Request) {
	started := time.Now()

	rawTarget := raw.RequestURI
	if rawTarget == "" {
		// A request built in process rather than read from a connection.
		rawTarget = raw.URL.EscapedPath()
	}
	resolved, ok := resolveTarget(rawTarget)
	if _, known := nodeMethods[raw.Method]; !ok || !known {
		// The Node service's HTTP adapter refused these before its router ran:
		// a bare 400, no request ID, no event. A method it did not know is one
		// of them, so a caller's own word never reaches an event as a method.
		writer.Header()[headerContentType] = nil
		writer.WriteHeader(http.StatusBadRequest)

		return
	}

	request := &Request{HTTP: raw, ID: newRequestID(), Route: protocol.UnmatchedRoute, Pathname: resolved.pathname}
	method := raw.Method
	if method == http.MethodHead {
		method = http.MethodGet
	}

	response := router.run(request, method, resolved.routed)

	if request.Route != protocol.RouteHealthz {
		duration := time.Since(started).Round(time.Millisecond).Milliseconds()
		event := protocol.Event{
			Event:          "control.http.completed",
			RequestID:      request.ID,
			HTTPMethod:     raw.Method,
			HTTPRoute:      request.Route,
			HTTPStatusCode: response.Status,
			DurationMs:     &duration,
			Outcome:        "ready",
			Kind:           string(request.previewKind),
		}
		level := telemetry.Info
		if response.Status >= 400 {
			event.Outcome = "failed"
		}
		if response.Status >= 500 {
			level = telemetry.Error
		}
		router.logger.Emit(level, event)
	}

	write(writer, raw, request.ID, response)
}

func write(writer http.ResponseWriter, raw *http.Request, requestID string, response Response) {
	defer closeStream(response)

	header := writer.Header()
	for name, values := range response.Header {
		header[name] = values
	}
	// Stamped on the response itself, so a handler cannot answer without it.
	header.Set("X-Request-Id", requestID)
	if header.Get(headerContentType) == "" {
		// Without this net/http would guess a type from the body.
		header[headerContentType] = nil
	}

	head := raw.Method == http.MethodHead
	if response.Stream == nil && !head && response.Status != http.StatusNoContent && response.Status != http.StatusNotModified {
		header.Set("Content-Length", strconv.Itoa(len(response.Body)))
	}
	writer.WriteHeader(response.Status)
	if head {
		return
	}

	if response.Stream != nil {
		copyStream(writer, response.Stream)

		return
	}
	_, _ = writer.Write(response.Body)
}

// copyStream forwards a streamed body chunk by chunk as it arrives. net/http
// holds a response head until 512 body bytes are written and a chunk until its
// buffer fills, so without the flushes a slow upstream would show the caller
// nothing, not even the status, until it finished.
func copyStream(writer http.ResponseWriter, stream io.Reader) {
	flusher, canFlush := writer.(http.Flusher)
	if canFlush {
		flusher.Flush()
	}

	buffer := make([]byte, 32<<10)
	for {
		count, err := stream.Read(buffer)
		if count > 0 {
			if _, writeErr := writer.Write(buffer[:count]); writeErr != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}
