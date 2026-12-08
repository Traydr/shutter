// Package control is Control's HTTP surface: the router every route is
// registered on, the request and response types handlers are written against,
// the two error-body families, and the process pieces around them (environment,
// shutdown, the Edge refresh record).
//
// # Conventions
//
// A handler is a plain function from a *Request to a Response:
//
//	router.Handle(http.MethodPost, protocol.RouteExecutorHeartbeat, func(request *control.Request) (control.Response, error) {
//		if !request.BearerMatches(executorToken(request.Param("kind"))) {
//			return control.Failure(http.StatusUnauthorized, "unauthorized"), nil
//		}
//		body, err := request.JSON()
//		if err != nil {
//			return control.Failure(http.StatusBadRequest, "request_invalid"), nil
//		}
//		...
//		return control.NoContent(), nil
//	})
//
// The router, not the handler, owns everything a handler could forget: it
// issues the request ID and stamps it on every response, names the matched
// route template for the log, emits the one `control.http.completed` event,
// and turns a returned error or a panic into the generic 500.
//
// A handler answers an expected failure with a Response and returns an error
// only for a fault. A route group may map errors it names to responses
// (Group.OnError); every other error is a defect: it is logged as
// `control.service.failed` by type name only and answered 500 `internal_error`.
//
// There are two error-body families, and a route uses the one its contract
// names. Internal and v1 routes answer `{"error":{"code":"..."}}` (Failure,
// Unauthorized). v2 and admin routes answer RFC 9457 problem details
// (Request.Problem, Request.ProblemDetail), which carry the request ID; build
// them from the Request so the ID is never left out.
//
// Path parameters arrive decoded (Request.Param); a header is read through
// Request.Header, which returns the string the Node service saw, so a token
// hashed here hashes to the value stored by either implementation. Nothing a
// handler reads from a request may reach a log: events carry the route
// template, never a path, query, header, body, or error message.
package control
