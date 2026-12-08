package control

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"testing"

	"shutter/internal/protocol"
)

// newBodyRouter serves one route that reports how it read its request.
func newBodyRouter(report func(request *Request) string) *Router {
	router := NewRouter(&recordingLogger{})
	router.Handle(http.MethodPost, protocol.RouteOptimize, func(request *Request) (Response, error) {
		return Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}}, Body: []byte(report(request))}, nil
	})

	return router
}

func TestJSONBodyIsReadAsTheNodeServiceReadIt(t *testing.T) {
	server := startServer(t, newBodyRouter(func(request *Request) string {
		body, err := request.JSON()
		switch {
		case errors.Is(err, ErrContentType):
			return "content-type"
		case errors.Is(err, ErrBodyInvalid):
			return "invalid"
		case err != nil:
			return "unexpected: " + err.Error()
		}
		encoded, _ := EncodeJSON(map[string]any{"keys": body.Keys, "a": body.Field("a").Text})

		return string(encoded)
	}))

	const target = "/internal/v2/optimize"
	cases := []struct {
		name    string
		request string
		want    string
	}{
		{"object", withBody("POST", target, `{"a":"x"}`, asJSON), `{"a":"x","keys":["a"]}`},
		{"content type with a parameter", withBody("POST", target, `{"a":"x"}`, "Content-Type: Application/JSON; charset=utf-8"), `{"a":"x","keys":["a"]}`},
		{"content type is a prefix match", withBody("POST", target, `{"a":"x"}`, "Content-Type: application/jsonl"), `{"a":"x","keys":["a"]}`},
		{"no content type", withBody("POST", target, `{"a":"x"}`), "content-type"},
		{"another content type", withBody("POST", target, `{"a":"x"}`, "Content-Type: text/plain"), "content-type"},
		{"content type is checked before the body", withBody("POST", target, `{`, "Content-Type: text/json"), "content-type"},
		{"byte-order mark", withBody("POST", target, "\xef\xbb\xbf"+`{"a":"x"}`, asJSON), `{"a":"x","keys":["a"]}`},
		{"two byte-order marks", withBody("POST", target, "\xef\xbb\xbf\xef\xbb\xbf"+`{"a":"x"}`, asJSON), "invalid"},
		{"surrounding whitespace", withBody("POST", target, " \n{\"a\":\"x\"}\t\r\n", asJSON), `{"a":"x","keys":["a"]}`},
		{"empty body", withBody("POST", target, "", asJSON), "invalid"},
		{"no body at all", bare("POST", target, asJSON), "invalid"},
		{"truncated", withBody("POST", target, `{"a":"x"`, asJSON), "invalid"},
		{"trailing text", withBody("POST", target, `{"a":"x"} x`, asJSON), "invalid"},
		{"trailing comma", withBody("POST", target, `{"a":"x",}`, asJSON), "invalid"},
		{"single quotes", withBody("POST", target, `{'a':'x'}`, asJSON), "invalid"},
		{"a scalar is a document", withBody("POST", target, `null`, asJSON), `{"a":"","keys":null}`},
		{"invalid UTF-8 in a string is replaced", withBody("POST", target, "{\"a\":\"\xff\"}", asJSON), `{"a":"` + "\xef\xbf\xbd" + `","keys":["a"]}`},
		{"undeclared length", chunked("POST", target, `{"a":"x"}`, asJSON), `{"a":"x","keys":["a"]}`},
		{"repeated key keeps its last value", withBody("POST", target, `{"a":"x","b":1,"a":"y"}`, asJSON), `{"a":"y","keys":["a","b"]}`},
		{"largest body", withBody("POST", target, `{"a":"`+strings.Repeat("x", MaxBodyBytes-8)+`"}`, asJSON), ""},
		{"body over the cap", withBody("POST", target, `{"a":"`+strings.Repeat("x", MaxBodyBytes-7)+`"}`, asJSON), "invalid"},
	}

	for _, vector := range cases {
		t.Run(vector.name, func(t *testing.T) {
			response := exchange(t, server, vector.request)
			if response.status != http.StatusOK {
				t.Fatalf("status %d", response.status)
			}
			if vector.want == "" {
				if response.body == "invalid" || response.body == "content-type" {
					t.Fatalf("refused as %q", response.body)
				}

				return
			}
			if response.body != vector.want {
				t.Errorf("read as %q, want %q", response.body, vector.want)
			}
		})
	}
}

func TestHeadersAreReadAsTheNodeServiceReadThem(t *testing.T) {
	server := startServer(t, newBodyRouter(func(request *Request) string {
		header, present := request.Header("authorization")
		token, bearer := request.BearerToken()
		digest := sha256.Sum256([]byte(token))
		encoded, _ := EncodeJSON([]any{header, present, token, bearer, hex.EncodeToString(digest[:4])})

		return string(encoded)
	}))

	const target = "/internal/v2/optimize"
	cases := []struct {
		name    string
		headers []string
		want    string
	}{
		{"absent", nil, `["",false,"",false,"e3b0c442"]`},
		{"bearer", []string{"Authorization: Bearer abc"}, `["Bearer abc",true,"abc",true,"ba7816bf"]`},
		{"header name case", []string{"AUTHORIZATION: Bearer abc"}, `["Bearer abc",true,"abc",true,"ba7816bf"]`},
		{"surrounding whitespace is not part of the value", []string{"Authorization:    Bearer  a \t "}, `["Bearer  a",true," a",true,"` + digestPrefix(" a") + `"]`},
		{"the prefix is exact", []string{"Authorization: bearer abc"}, `["bearer abc",true,"bearer abc",false,"` + digestPrefix("bearer abc") + `"]`},
		{"another scheme", []string{"Authorization: Basic abc"}, `["Basic abc",true,"Basic abc",false,"` + digestPrefix("Basic abc") + `"]`},
		{"repeated headers are joined", []string{"Authorization: Bearer a", "Authorization: Bearer b"},
			`["Bearer a, Bearer b",true,"a, Bearer b",true,"` + digestPrefix("a, Bearer b") + `"]`},
		// Node decodes header bytes as Latin-1: the two bytes of a UTF-8 "é"
		// are two characters, and the token's digest is over their UTF-8 form.
		{"bytes are Latin-1 characters", []string{"Authorization: Bearer caf\xc3\xa9"},
			`["Bearer caf` + latinE + `",true,"caf` + latinE + `",true,"` + digestPrefix("caf"+latinE) + `"]`},
	}

	for _, vector := range cases {
		t.Run(vector.name, func(t *testing.T) {
			response := exchange(t, server, withBody("POST", target, "", vector.headers...))
			if response.body != vector.want {
				t.Errorf("read as %s, want %s", response.body, vector.want)
			}
		})
	}
}

// latinE is the two bytes of a UTF-8 "e with acute" read as two Latin-1
// characters and written back as UTF-8.
const latinE = "\xc3\x83\xc2\xa9"

func digestPrefix(text string) string {
	digest := sha256.Sum256([]byte(text))

	return hex.EncodeToString(digest[:4])
}

func requestWith(header http.Header) *Request {
	return &Request{HTTP: &http.Request{Method: http.MethodPost, Header: header}}
}

func bearerHeader(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

func TestBearerMatchesComparesAgainstTheConfiguredToken(t *testing.T) {
	first := strings.Repeat("a", 32)
	second := strings.Repeat("b", 32)

	if !requestWith(bearerHeader(first)).BearerMatches(first) {
		t.Error("the configured token was refused")
	}
	if requestWith(bearerHeader(second)).BearerMatches(first) {
		t.Error("another token was accepted")
	}
	if !requestWith(bearerHeader(second)).BearerMatches(second) {
		t.Error("the newly configured token was refused")
	}
	if requestWith(bearerHeader(first + "a")).BearerMatches(first) {
		t.Error("a longer token was accepted")
	}
	if requestWith(bearerHeader(first[:31])).BearerMatches(first) {
		t.Error("a prefix of the token was accepted")
	}
}

func TestBearerMatchesFailsClosed(t *testing.T) {
	token := strings.Repeat("a", 32)

	cases := map[string]struct {
		header   http.Header
		expected string
	}{
		"no configured token":       {bearerHeader(token), ""},
		"short configured token":    {bearerHeader("short"), "short"},
		"31-character token":        {bearerHeader(token[:31]), token[:31]},
		"no header":                 {http.Header{}, token},
		"another scheme":            {http.Header{"Authorization": {"Basic " + token}}, token},
		"lowercase scheme":          {http.Header{"Authorization": {"bearer " + token}}, token},
		"no space after the scheme": {http.Header{"Authorization": {"Bearer" + token}}, token},
		"the bare token":            {http.Header{"Authorization": {token}}, token},
		"empty header":              {http.Header{"Authorization": {""}}, token},
		"two headers":               {http.Header{"Authorization": {"Bearer " + token, "Bearer " + token}}, token},
	}

	for name, vector := range cases {
		if requestWith(vector.header).BearerMatches(vector.expected) {
			t.Errorf("%s: authorized", name)
		}
	}
}

func TestBearerMatchesCountsLengthAsJavaScriptDoes(t *testing.T) {
	// Sixteen characters outside the Basic Multilingual Plane are 32 UTF-16
	// code units, which is how the Node service measured a token.
	token := strings.Repeat("\U0001F600", 16)
	// The header arrives as bytes, which Node reads as Latin-1 characters; no
	// request can present this token, in either implementation.
	if requestWith(bearerHeader(token)).BearerMatches(token) {
		t.Error("a non-Latin-1 token was matched from header bytes")
	}

	latin := strings.Repeat("\xc3\xa9", 32)
	if !requestWith(http.Header{"Authorization": {"Bearer " + strings.Repeat("\xe9", 32)}}).BearerMatches(latin) {
		t.Error("a Latin-1 token sent as Latin-1 bytes was refused")
	}
}
