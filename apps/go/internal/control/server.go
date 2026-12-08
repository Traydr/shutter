package control

import (
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"time"
)

// NewServer builds the HTTP server Control listens with. The limits are the
// Node server's: 16 KiB of request headers, a minute to send them, five
// minutes to send the whole request, and six seconds for an idle connection
// to send its next one (Node's five-second keep-alive timeout plus the one
// second it adds before it closes the socket). Responses have no deadline: an optimization streams
// for as long as imgproxy takes. `OPTIONS *` goes to the router, which refuses
// it as the Node service did, rather than to net/http's built-in answer.
//
// net/http's own log is discarded: it writes plain text that names the remote
// address, outside the allowlisted events, for a connection it gives up on.
func NewServer(handler http.Handler, port int) *http.Server {
	return &http.Server{
		Addr:                         net.JoinHostPort("", strconv.Itoa(port)),
		Handler:                      handler,
		ReadHeaderTimeout:            time.Minute,
		ReadTimeout:                  5 * time.Minute,
		IdleTimeout:                  6 * time.Second,
		MaxHeaderBytes:               16 << 10,
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     log.New(io.Discard, "", 0),
	}
}
