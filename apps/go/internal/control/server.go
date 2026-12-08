package control

import (
	"net"
	"net/http"
	"strconv"
	"time"
)

// NewServer builds the HTTP server Control listens with. The limits are the
// Node server's: 16 KiB of request headers, a minute to send them, five
// minutes to send the whole request. Responses have no deadline: an
// optimization streams for as long as imgproxy takes. `OPTIONS *` goes to the
// router, which refuses it as the Node service did, rather than to net/http's
// built-in answer.
func NewServer(handler http.Handler, port int) *http.Server {
	return &http.Server{
		Addr:                         net.JoinHostPort("", strconv.Itoa(port)),
		Handler:                      handler,
		ReadHeaderTimeout:            time.Minute,
		ReadTimeout:                  5 * time.Minute,
		IdleTimeout:                  2 * time.Minute,
		MaxHeaderBytes:               16 << 10,
		DisableGeneralOptionsHandler: true,
	}
}
