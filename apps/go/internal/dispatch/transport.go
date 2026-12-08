package dispatch

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"time"
)

// errReplyTooLarge is a wake reply longer than MaxWakeReplyBytes.
var errReplyTooLarge = errors.New("wake reply is too large")

// wakeKeepAlive is the TCP keepalive interval of a wake's connection, which
// keeps a long, silent wake from being dropped on the way.
const wakeKeepAlive = 60 * time.Second

// NewHTTPWakeRequest is the production wake transport. A wake's reply arrives
// only when its invocation ends, up to the ten-minute attempt deadline later,
// so the client has no response-header timeout: the wake's context is its only
// deadline. A fresh connection per wake leaves no idle keep-alive socket to an
// Executor that should be going back to sleep. Redirects are not followed and
// no proxy is used: an Executor is an address on the private network.
func NewHTTPWakeRequest() WakeRequest {
	transport := &http.Transport{
		Proxy:             nil,
		DialContext:       (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: wakeKeepAlive}).DialContext,
		DisableKeepAlives: true,
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return func(ctx context.Context, wakeURL string, token string) (WakeReply, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, wakeURL, http.NoBody)
		if err != nil {
			return WakeReply{}, err
		}
		request.Header.Set("Authorization", "Bearer "+token)
		request.ContentLength = 0

		response, err := client.Do(request)
		if err != nil {
			return WakeReply{}, err
		}
		defer func() { _ = response.Body.Close() }()

		body, err := io.ReadAll(io.LimitReader(response.Body, MaxWakeReplyBytes+1))
		if err != nil {
			return WakeReply{}, err
		}
		if len(body) > MaxWakeReplyBytes {
			return WakeReply{}, errReplyTooLarge
		}

		return WakeReply{Status: response.StatusCode, Body: string(body)}, nil
	}
}
