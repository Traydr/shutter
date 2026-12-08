// Package imgproxy is Control's side of Image Optimization: the imgproxy
// configuration decoded once at boot, the signed request for one optimization,
// and the keep-alive transport that sends it.
package imgproxy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Config holds the imgproxy variables as the environment supplies them.
type Config struct {
	BaseURL string
	Key     string
	Salt    string
	Secret  string
}

// Endpoint is the imgproxy configuration decoded once, at boot: the origin, the
// signing key and salt as bytes, and the authorization header. Every
// optimization signs with these, so a malformed value fails the boot instead of
// every request.
type Endpoint struct {
	Origin        string
	Key           []byte
	Salt          []byte
	Authorization string
}

// The imgproxy variables a ConfigurationError can name.
const (
	VariableBaseURL = "IMGPROXY_BASE_URL"
	VariableKey     = "IMGPROXY_KEY"
	VariableSalt    = "IMGPROXY_SALT"
	VariableSecret  = "IMGPROXY_SECRET"
)

// ConfigurationError is a supplied imgproxy variable that cannot be used. It
// names the variable, never its value.
type ConfigurationError struct {
	Variable string
	Message  string
}

func (err *ConfigurationError) Error() string { return err.Message }

const (
	// RequestTimeout is how long Control waits for imgproxy: past imgproxy's own
	// IMGPROXY_TIMEOUT of 45 seconds (.railway/railway.ts), so imgproxy answers
	// its own timeout first, and no longer, so an exchange that imgproxy has
	// abandoned does not hold the request open.
	RequestTimeout = 50 * time.Second
	// IdleSocketTimeout is how long an idle connection to imgproxy stays in the
	// pool. imgproxy closes a connection idle for IMGPROXY_KEEP_ALIVE_TIMEOUT,
	// 10 seconds by default; reusing a socket the server is closing fails the
	// request, so Control lets go first.
	IdleSocketTimeout = 8 * time.Second
)

// maxSafeInteger is the largest width JavaScript's Number carries exactly.
const maxSafeInteger = 1<<53 - 1

func decodeHex(variable string, value string) ([]byte, error) {
	decoded, err := hex.DecodeString(value)
	if value == "" || err != nil {
		return nil, &ConfigurationError{Variable: variable, Message: variable + " must be non-empty hexadecimal"}
	}

	return decoded, nil
}

func hostCharacters(host string) bool {
	for i := 0; i < len(host); i++ {
		c := host[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '.' && c != '_' {
			return false
		}
	}

	return host != ""
}

// endsInNumber reports a host a browser reads as an IPv4 address: one whose
// last label is decimal or `0x` hexadecimal.
func endsInNumber(host string) bool {
	last := strings.TrimSuffix(host, ".")
	if dot := strings.LastIndexByte(last, '.'); dot >= 0 {
		last = last[dot+1:]
	}
	if last == "" {
		return false
	}
	if hexDigits, found := strings.CutPrefix(last, "0x"); found {
		last = hexDigits
		if last == "" {
			return true
		}
		for i := 0; i < len(last); i++ {
			c := last[i]
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}

		return true
	}
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			return false
		}
	}

	return true
}

// origin reads an HTTP(S) origin and returns it the way a browser serializes
// it: lowercase, without the scheme's default port. It accepts a strict subset
// of what the WHATWG URL parser accepts, so a value this port cannot be sure to
// read the same way fails the boot rather than point Control somewhere else.
func origin(value string) (string, error) {
	invalid := &ConfigurationError{Variable: VariableBaseURL, Message: "IMGPROXY_BASE_URL must be an HTTP(S) origin"}

	parsed, err := url.Parse(value)
	if err != nil || parsed.Opaque != "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", invalid
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", invalid
	}
	if parsed.EscapedPath() != "" && parsed.EscapedPath() != "/" {
		return "", invalid
	}

	host := strings.ToLower(parsed.Hostname())
	switch {
	case strings.HasPrefix(parsed.Host, "["):
		address, err := netip.ParseAddr(host)
		if err != nil || !address.Is6() || address.Is4In6() || address.Zone() != "" {
			return "", invalid
		}
		host = "[" + address.String() + "]"
	case !hostCharacters(host):
		return "", invalid
	case endsInNumber(host):
		address, err := netip.ParseAddr(host)
		if err != nil || !address.Is4() {
			return "", invalid
		}
	}

	port := parsed.Port()
	if port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return "", invalid
		}
		port = strconv.FormatUint(number, 10)
	}
	if port == "" || scheme == "http" && port == "80" || scheme == "https" && port == "443" {
		return scheme + "://" + host, nil
	}

	return scheme + "://" + host + ":" + port, nil
}

// ParseConfig decodes the imgproxy variables. The error is a
// *ConfigurationError naming the variable that cannot be used.
func ParseConfig(config Config) (Endpoint, error) {
	if len(config.Secret) < 32 {
		return Endpoint{}, &ConfigurationError{
			Variable: VariableSecret, Message: "IMGPROXY_SECRET must be at least 32 characters",
		}
	}

	baseOrigin, err := origin(config.BaseURL)
	if err != nil {
		return Endpoint{}, err
	}
	key, err := decodeHex(VariableKey, config.Key)
	if err != nil {
		return Endpoint{}, err
	}
	salt, err := decodeHex(VariableSalt, config.Salt)
	if err != nil {
		return Endpoint{}, err
	}

	return Endpoint{Origin: baseOrigin, Key: key, Salt: salt, Authorization: "Bearer " + config.Secret}, nil
}

// Optimization is one Image Optimization to delegate: fit the source to a
// width, at a quality, as WebP.
type Optimization struct {
	SourceURL string
	Width     int
	Quality   int
}

// ErrOptimization reports an optimization imgproxy must not be asked for. It
// carries no part of the source URL.
var ErrOptimization = errors.New("the optimization is not valid")

// httpsWithoutCredentialsOrFragment is the last check before a source URL is
// handed to imgproxy. The routes validate a locator against the Space's
// allowlist first; this only keeps a URL of another scheme, with credentials,
// or with a fragment from ever being signed.
func httpsWithoutCredentialsOrFragment(sourceURL string) bool {
	const scheme = "https://"
	if len(sourceURL) <= len(scheme) || !strings.EqualFold(sourceURL[:len(scheme)], scheme) {
		return false
	}

	rest := sourceURL[len(scheme):]
	authority := rest
	if end := strings.IndexAny(rest, "/\\?#"); end >= 0 {
		authority = rest[:end]
	}
	if authority == "" || strings.ContainsRune(authority, '@') {
		return false
	}
	if hash := strings.IndexByte(rest, '#'); hash >= 0 && hash != len(rest)-1 {
		return false
	}
	return true
}

// Request is the signed imgproxy request for one optimization.
type Request struct {
	URL string
	// Authorization is the value of the request's Authorization header.
	Authorization string
}

// BuildRequest signs the width-only WebP request for one optimization.
func BuildRequest(optimization Optimization, endpoint Endpoint) (Request, error) {
	if !httpsWithoutCredentialsOrFragment(optimization.SourceURL) ||
		optimization.Width <= 0 || int64(optimization.Width) > maxSafeInteger ||
		optimization.Quality <= 0 || optimization.Quality > 100 {
		return Request{}, ErrOptimization
	}

	source := base64.RawURLEncoding.EncodeToString([]byte(optimization.SourceURL))
	processingPath := "/rs:fit:" + strconv.Itoa(optimization.Width) + ":0:0/q:" +
		strconv.Itoa(optimization.Quality) + "/" + source + ".webp"

	mac := hmac.New(sha256.New, endpoint.Key)
	mac.Write(endpoint.Salt)
	mac.Write([]byte(processingPath))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	return Request{URL: endpoint.Origin + "/" + signature + processingPath, Authorization: endpoint.Authorization}, nil
}

// ErrEncodedBody reports an answer with a Content-Encoding. The request asks
// for none and the transport decodes none, so an encoded body would reach the
// Edge as corrupt image bytes.
var ErrEncodedBody = errors.New("imgproxy answered with an encoding Control did not ask for")

// ErrBodilessStatus reports a status that carries no body, which is never an image.
var ErrBodilessStatus = errors.New("imgproxy answered with a status that has no body")

// Response is imgproxy's answer. The caller streams Body and must close it;
// closing it early abandons the exchange.
type Response struct {
	Status int
	Header http.Header
	Body   io.ReadCloser
}

// OK reports a success status. Anything else fails the optimization: imgproxy
// does not redirect, and a redirect is never followed.
func (response *Response) OK() bool {
	return response.Status >= 200 && response.Status <= 299
}

// Transport sends imgproxy requests over a dedicated keep-alive pool whose idle
// connections expire before imgproxy's do.
type Transport struct {
	client *http.Client
	pool   *http.Transport
	limit  time.Duration
}

// NewTransport builds the transport. idleSocketTimeout is how long an idle
// connection stays pooled; zero means IdleSocketTimeout.
func NewTransport(idleSocketTimeout time.Duration) *Transport {
	if idleSocketTimeout <= 0 {
		idleSocketTimeout = IdleSocketTimeout
	}

	pool := &http.Transport{
		// imgproxy is reached directly on the private network, never through a proxy.
		Proxy:               nil,
		IdleConnTimeout:     idleSocketTimeout,
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 64,
		// No Accept-Encoding is sent and no body is decoded.
		DisableCompression: true,
		ForceAttemptHTTP2:  false,
	}

	return &Transport{
		client: &http.Client{
			Transport: pool,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		pool:  pool,
		limit: RequestTimeout,
	}
}

// cancelOnClose ends the exchange's context when the body is closed, so the
// time limit covers the body and nothing outlives the caller.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (body cancelOnClose) Close() error {
	err := body.ReadCloser.Close()
	body.cancel()

	return err
}

// Fetch sends one imgproxy request. The exchange, body included, ends when ctx
// ends or after RequestTimeout, so an abandoned render is not left running. A
// non-OK status is returned for the caller to fail, with its body still open.
func (transport *Transport) Fetch(ctx context.Context, request Request) (*Response, error) {
	ctx, cancel := context.WithTimeout(ctx, transport.limit)

	outgoing, err := http.NewRequestWithContext(ctx, http.MethodGet, request.URL, nil)
	if err != nil {
		cancel()

		return nil, err
	}
	outgoing.Header.Set("Authorization", request.Authorization)
	// Go would otherwise name itself; the Node transport sent no User-Agent.
	outgoing.Header.Set("User-Agent", "")

	incoming, err := transport.client.Do(outgoing)
	if err != nil {
		cancel()

		return nil, err
	}

	if encoding := incoming.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		_ = incoming.Body.Close()
		cancel()

		return nil, ErrEncodedBody
	}
	if incoming.StatusCode == http.StatusNoContent || incoming.StatusCode == http.StatusResetContent {
		_ = incoming.Body.Close()
		cancel()

		return nil, ErrBodilessStatus
	}

	return &Response{
		Status: incoming.StatusCode,
		Header: incoming.Header,
		Body:   cancelOnClose{ReadCloser: incoming.Body, cancel: cancel},
	}, nil
}

// Close closes the pooled connections.
func (transport *Transport) Close() {
	transport.pool.CloseIdleConnections()
}
