package control

import "net/http"

// RFC 9457 problem responses for the v2 and admin JSON endpoints. `code` is the
// member clients branch on; `type` derives from it. Nothing else about the
// request enters the body (docs/contracts/v2/errors.md).

// ProblemTypeBase prefixes a problem code to make its `type` URI.
const ProblemTypeBase = "https://shutter.traydr.dev/problems/"

// ProblemCode is a problem a v2 or admin route may answer with.
type ProblemCode string

const (
	ProblemUnauthorized       ProblemCode = "unauthorized"
	ProblemNotFound           ProblemCode = "not_found"
	ProblemRequestInvalid     ProblemCode = "request_invalid"
	ProblemServiceUnavailable ProblemCode = "service_unavailable"
	ProblemConfigurationError ProblemCode = "configuration_error"
	ProblemInternalInvariant  ProblemCode = "internal_invariant"
	ProblemConflict           ProblemCode = "conflict"
	ProblemPayloadTooLarge    ProblemCode = "payload_too_large"
)

var problemStatus = map[ProblemCode]int{
	ProblemUnauthorized:       http.StatusUnauthorized,
	ProblemNotFound:           http.StatusNotFound,
	ProblemRequestInvalid:     http.StatusBadRequest,
	ProblemServiceUnavailable: http.StatusServiceUnavailable,
	ProblemConfigurationError: http.StatusServiceUnavailable,
	ProblemInternalInvariant:  http.StatusConflict,
	ProblemConflict:           http.StatusConflict,
	ProblemPayloadTooLarge:    http.StatusRequestEntityTooLarge,
}

var reasonPhrase = map[int]string{
	http.StatusBadRequest:            "Bad Request",
	http.StatusUnauthorized:          "Unauthorized",
	http.StatusNotFound:              "Not Found",
	http.StatusConflict:              "Conflict",
	http.StatusRequestEntityTooLarge: "Content Too Large",
	http.StatusServiceUnavailable:    "Service Unavailable",
}

// Status is the HTTP status a problem code answers with; 0 for an unknown code.
func (code ProblemCode) Status() int { return problemStatus[code] }

// ProblemDetails is the body of a problem response, in wire order.
type ProblemDetails struct {
	Type   string      `json:"type"`
	Title  string      `json:"title"`
	Status int         `json:"status"`
	Code   ProblemCode `json:"code"`
	// Detail says which input was rejected, in the registry's own words. Only
	// the admin routes set it: their caller is an operator who has to fix the
	// input, and the registry's messages name no secret, locator, or upstream response.
	Detail    string `json:"detail,omitempty"`
	RequestID string `json:"requestId,omitempty"`
}

// Problem builds a problem response. Handlers use Request.Problem and
// Request.ProblemDetail, which fill in the request ID.
func Problem(code ProblemCode, requestID string, detail string) Response {
	status, known := problemStatus[code]
	if !known {
		return Response{fault: errUnknownProblem}
	}

	response := JSON(status, ProblemDetails{
		Type:      ProblemTypeBase + string(code),
		Title:     reasonPhrase[status],
		Status:    status,
		Code:      code,
		Detail:    detail,
		RequestID: requestID,
	}).With(headerContentType, contentTypeProblem).NoStore()
	if code == ProblemUnauthorized {
		response = response.With("Www-Authenticate", "Bearer")
	}

	return response
}
