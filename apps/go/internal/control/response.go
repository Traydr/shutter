package control

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
)

// Response is what a handler answers with. Build one with JSON, Failure,
// NoContent, Stream, or a Request's Problem methods, and add headers with With.
type Response struct {
	Status int
	Header http.Header
	// Body is the whole body. A HEAD request is answered without it.
	Body []byte
	// Stream, when set, is copied to the caller instead of Body and then closed.
	Stream io.ReadCloser
	// fault is a response that could not be built; the router answers 500 for it.
	fault error
}

const (
	headerCacheControl = "Cache-Control"
	headerContentType  = "Content-Type"
	noStore            = "private, no-store"
	contentTypeJSON    = "application/json"
	contentTypeProblem = "application/problem+json"
)

// With returns the response with one more header.
func (response Response) With(name string, value string) Response {
	header := response.Header.Clone()
	if header == nil {
		header = http.Header{}
	}
	header.Set(name, value)
	response.Header = header

	return response
}

// NoStore returns the response marked `cache-control: private, no-store`.
func (response Response) NoStore() Response {
	return response.With(headerCacheControl, noStore)
}

// EncodeJSON writes a value as JSON.stringify would: no HTML escaping, and
// U+2028 and U+2029 left as they are. A wire type controls its key order with
// its field order or its own MarshalJSON.
func EncodeJSON(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}

	return unescapeLineSeparators(bytes.TrimSuffix(out.Bytes(), []byte("\n"))), nil
}

// unescapeLineSeparators undoes the one escape encoding/json adds that
// JSON.stringify does not, the ones for U+2028 and U+2029.
func unescapeLineSeparators(encoded []byte) []byte {
	if !bytes.Contains(encoded, []byte(`\u202`)) {
		return encoded
	}

	out := make([]byte, 0, len(encoded))
	for i := 0; i < len(encoded); i++ {
		if encoded[i] != '\\' || i+1 >= len(encoded) {
			out = append(out, encoded[i])

			continue
		}
		if i+5 < len(encoded) && string(encoded[i+1:i+5]) == "u202" && (encoded[i+5] == '8' || encoded[i+5] == '9') {
			out = append(out, 0xe2, 0x80, 0xa8+encoded[i+5]-'8')
			i += 5

			continue
		}
		// Any other escape, `\\` included, is copied whole so its second
		// character is never read as the start of an escape.
		out = append(out, encoded[i], encoded[i+1])
		i++
	}

	return out
}

// JSON is a JSON response with the given status.
func JSON(status int, value any) Response {
	body, err := EncodeJSON(value)
	if err != nil {
		return Response{fault: err}
	}

	return rawJSON(status, body)
}

func rawJSON(status int, body []byte) Response {
	return Response{Status: status, Header: http.Header{headerContentType: {contentTypeJSON}}, Body: body}
}

// Failure is the error body of the internal and v1 routes:
// `{"error":{"code":"..."}}`, never cacheable. code is a constant the route's
// contract names, never text from a request or an error.
func Failure(status int, code string) Response {
	type failure struct {
		Code string `json:"code"`
	}

	return JSON(status, struct {
		Error failure `json:"error"`
	}{failure{code}}).NoStore()
}

// Unauthorized is the 401 of a route guarded by a service bearer token; it
// names the scheme. A Space-token route answers Failure(401, "unauthorized")
// without the challenge.
func Unauthorized() Response {
	return Failure(http.StatusUnauthorized, "unauthorized").With("Www-Authenticate", "Bearer")
}

// Empty is a response with a status and no body or content type.
func Empty(status int) Response {
	return Response{Status: status, Header: http.Header{}}
}

// NoContent is the bare 204.
func NoContent() Response {
	return Empty(http.StatusNoContent)
}

// Stream answers with a body read from elsewhere, such as an upstream
// response. The router closes body after copying it, or without reading it
// when the response is never written.
func Stream(status int, header http.Header, body io.ReadCloser) Response {
	if header == nil {
		header = http.Header{}
	}

	return Response{Status: status, Header: header, Stream: body}
}

// internalError is the answer to every uncaught fault: a code defect, not a
// retry-me signal, so 500 rather than 503.
func internalError() Response {
	return Failure(http.StatusInternalServerError, "internal_error")
}

// notFound is the answer to a request no route serves.
func notFound() Response {
	return Response{
		Status: http.StatusNotFound,
		Header: http.Header{headerContentType: {"text/plain; charset=UTF-8"}},
		Body:   []byte("404 Not Found"),
	}
}
