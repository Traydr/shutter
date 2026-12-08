package control

import (
	_ "embed"
	"net/http"

	"shutter/internal/protocol"
)

// The favicons are copies of /assets/favicon.svg and /assets/favicon.ico at
// the repository root, which every Shutter service serves. A Go module cannot
// embed a file outside itself, so they are copied here and kept equal by a check.

//go:embed assets/favicon.svg
var faviconSVG []byte

//go:embed assets/favicon.ico
var faviconICO []byte

func favicon(contentType string, body []byte) Handler {
	return func(*Request) (Response, error) {
		return Response{
			Status: http.StatusOK,
			Header: http.Header{
				headerContentType:        {contentType},
				headerCacheControl:       {"public, max-age=86400"},
				"X-Content-Type-Options": {"nosniff"},
			},
			Body: body,
		}, nil
	}
}

// RegisterStatic registers the routes that need no configuration and no
// credential: the two favicons and the health check.
func RegisterStatic(router *Router) {
	router.Handle(http.MethodGet, "/favicon.svg", favicon("image/svg+xml", faviconSVG))
	router.Handle(http.MethodGet, "/favicon.ico", favicon("image/x-icon", faviconICO))
	router.Handle(http.MethodGet, protocol.RouteHealthz, func(*Request) (Response, error) {
		return rawJSON(http.StatusOK, []byte(`{"ok":true,"service":"control"}`)), nil
	})
}
