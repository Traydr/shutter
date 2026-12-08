package control

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"shutter/internal/protocol"
	"shutter/internal/schema"
)

// Request is one request being served, as a handler sees it.
type Request struct {
	// HTTP is the underlying request, for what this type does not wrap.
	HTTP *http.Request
	// ID is the request ID Control issued. A caller-supplied one is ignored.
	ID string
	// Route is the matched route template, or protocol.UnmatchedRoute.
	Route string
	// Pathname is the request path as a URL parser reports it: dot segments
	// resolved, escapes as written. A Location header that names this resource
	// repeats it.
	Pathname string

	parameters  map[string]string
	previewKind protocol.PreviewKind
	// buffered is a body a group's size limit already read.
	buffered    []byte
	hasBuffered bool
}

// Context is the request's context; it ends when the caller disconnects.
func (request *Request) Context() context.Context {
	return request.HTTP.Context()
}

// Param returns a decoded path parameter of the matched route, "" when the
// route has none by that name.
func (request *Request) Param(name string) string {
	return request.parameters[name]
}

// SetPreviewKind names the preview kind this request worked on, so its
// completion event carries it.
func (request *Request) SetPreviewKind(kind protocol.PreviewKind) {
	request.previewKind = kind
}

// nodeHeaderString is a header value as the Node service read it: Node decodes
// header bytes as Latin-1, so each byte is one character. Code that hashes a
// header (an API token) hashes this string's UTF-8 form, in either service.
func nodeHeaderString(raw string) string {
	ascii := true
	for i := 0; i < len(raw); i++ {
		if raw[i] >= 0x80 {
			ascii = false

			break
		}
	}
	if ascii {
		return raw
	}

	var out strings.Builder
	for i := 0; i < len(raw); i++ {
		out.WriteRune(rune(raw[i]))
	}

	return out.String()
}

// Header returns a request header as the Node service read it: repeated
// headers joined with ", ", bytes decoded as Latin-1. The second result is
// false when the request carries no such header.
func (request *Request) Header(name string) (string, bool) {
	values := request.HTTP.Header.Values(name)
	if len(values) == 0 {
		return "", false
	}

	return nodeHeaderString(strings.Join(values, ", ")), true
}

const bearerPrefix = "Bearer "

// BearerToken returns the token of an `Authorization: Bearer` header. The
// prefix is matched exactly; false means the request carries no bearer token.
func (request *Request) BearerToken() (string, bool) {
	header, present := request.Header("authorization")
	if !present {
		return "", false
	}

	return strings.CutPrefix(header, bearerPrefix)
}

// MinimumTokenLength is the shortest service token Control accepts. A shorter
// configured token authorizes nothing, so an unset or stub value cannot open a route.
const MinimumTokenLength = 32

// BearerMatches reports whether the request's bearer token is the expected
// service token, compared in constant time over SHA-256 digests. It fails
// closed: an empty or short expected token matches no request.
func (request *Request) BearerMatches(expected string) bool {
	if schema.Length(expected) < MinimumTokenLength {
		return false
	}

	presented, present := request.BearerToken()
	if !present {
		return false
	}

	presentedDigest := sha256.Sum256([]byte(presented))
	expectedDigest := sha256.Sum256([]byte(expected))

	return subtle.ConstantTimeCompare(presentedDigest[:], expectedDigest[:]) == 1
}

// MaxBodyBytes is the largest JSON body any route reads. The largest
// legitimate one, a submission carrying a Source Capability, is under 16 KiB.
const MaxBodyBytes = 1 << 20

var byteOrderMark = []byte{0xef, 0xbb, 0xbf}

// hasBody reports a request that can carry a body. GET and HEAD bodies are ignored.
func (request *Request) hasBody() bool {
	return request.HTTP.Method != http.MethodGet && request.HTTP.Method != http.MethodHead
}

// readBody reads at most limit bytes of the body. It reports false when the
// body is longer.
func (request *Request) readBody(limit int64) ([]byte, bool, error) {
	if request.hasBuffered {
		return request.buffered, int64(len(request.buffered)) <= limit, nil
	}
	if !request.hasBody() || request.HTTP.Body == nil {
		return nil, true, nil
	}

	data, err := io.ReadAll(io.LimitReader(request.HTTP.Body, limit+1))
	if err != nil {
		return nil, true, err
	}

	return data, int64(len(data)) <= limit, nil
}

// JSON reads the request body as one JSON document. It refuses, in order, a
// body that does not declare `application/json` (ErrContentType), and one
// that is empty, too long, unreadable, or not JSON (ErrBodyInvalid). A leading
// UTF-8 byte-order mark is skipped, as the Node service skipped it.
func (request *Request) JSON() (schema.Value, error) {
	contentType, _ := request.Header("content-type")
	if !strings.HasPrefix(strings.ToLower(contentType), contentTypeJSON) {
		return schema.Value{}, ErrContentType
	}

	data, withinLimit, err := request.readBody(MaxBodyBytes)
	if err != nil {
		return schema.Value{}, ErrBodyInvalid
	}
	if !withinLimit {
		return schema.Value{}, ErrBodyTooLarge
	}
	data = bytes.TrimPrefix(data, byteOrderMark)
	if !json.Valid(data) {
		return schema.Value{}, ErrBodyInvalid
	}

	value, err := schema.Decode(data)
	if err != nil {
		return schema.Value{}, ErrBodyInvalid
	}

	return value, nil
}

// IsBodyError reports an error from Request.JSON.
func IsBodyError(err error) bool {
	return errors.Is(err, ErrContentType) || errors.Is(err, ErrBodyInvalid)
}

// Problem is a problem response for this request, carrying its ID.
func (request *Request) Problem(code ProblemCode) Response {
	return Problem(code, request.ID, "")
}

// ProblemDetail is a problem response that also says which input was rejected.
// detail must name no secret, locator, or upstream response.
func (request *Request) ProblemDetail(code ProblemCode, detail string) Response {
	return Problem(code, request.ID, detail)
}
