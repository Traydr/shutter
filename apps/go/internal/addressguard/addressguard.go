// Package addressguard keeps a fetch Control makes on an operator's behalf off
// Control's own network. A Space's allowlist checks origins, not destinations,
// so the admin resolver test resolves the host, refuses private and loopback
// addresses, and connects only to an address it checked.
package addressguard

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Lookup returns every address a hostname resolves to, as dotted or colon notation.
type Lookup func(ctx context.Context, hostname string) ([]string, error)

// DNS is the Lookup that asks the system resolver.
func DNS(ctx context.Context, hostname string) ([]string, error) {
	return net.DefaultResolver.LookupHost(ctx, hostname)
}

var (
	// ErrLoopback reports a loopback hostname.
	ErrLoopback = errors.New("the host is loopback")
	// ErrUnresolved reports a hostname without an address.
	ErrUnresolved = errors.New("the host does not resolve")
	// ErrPrivate reports a host that is, or resolves to, a private address.
	ErrPrivate = errors.New("the host resolves to a private address")
)

// privateIPv4 reports loopback, link-local, private, carrier-grade NAT,
// unspecified, multicast, and reserved ranges.
func privateIPv4(address netip.Addr) bool {
	octets := address.As4()
	a, b := octets[0], octets[1]

	return a == 0 ||
		a == 10 ||
		a == 127 ||
		a == 169 && b == 254 ||
		a == 172 && b >= 16 && b <= 31 ||
		a == 192 && b == 168 ||
		a == 100 && b >= 64 && b <= 127 ||
		a >= 224
}

// embeddedIPv4 returns the IPv4 address an IPv6 address embeds: IPv4-mapped
// (`::ffff:a.b.c.d`, however it is spelled) and the deprecated IPv4-compatible
// form (`::a.b.c.d`).
func embeddedIPv4(address netip.Addr) (netip.Addr, bool) {
	bytes := address.As16()
	for _, value := range bytes[:10] {
		if value != 0 {
			return netip.Addr{}, false
		}
	}
	mapped := bytes[10] == 0xff && bytes[11] == 0xff
	compatible := bytes[10] == 0 && bytes[11] == 0
	if !mapped && !compatible {
		return netip.Addr{}, false
	}

	return netip.AddrFrom4([4]byte(bytes[12:16])), true
}

func privateIPv6(address netip.Addr) bool {
	if embedded, found := embeddedIPv4(address); found {
		// `::` and `::1` are the IPv4-compatible forms of 0.0.0.0 and 0.0.0.1.
		return privateIPv4(embedded)
	}

	bytes := address.As16()

	return bytes[0]&0xfe == 0xfc || // fc00::/7, unique local
		bytes[0] == 0xfe && bytes[1]&0xc0 == 0x80 || // fe80::/10, link-local
		bytes[0] == 0xff // ff00::/8, multicast
}

// IsPrivateAddress reports whether an address is one Control must not fetch
// from. Anything that is not an IP address is private, and so is an IPv6
// address with a zone, which only ever names a local link.
func IsPrivateAddress(address string) bool {
	parsed, err := netip.ParseAddr(address)
	if err != nil || parsed.Zone() != "" {
		return true
	}
	if parsed.Is4() {
		return privateIPv4(parsed)
	}

	return privateIPv6(parsed)
}

// AssertPublicHost refuses a host that is, or resolves to, a private address,
// and returns the addresses it accepted so the caller can connect to one of
// exactly those. A nil resolve asks DNS.
func AssertPublicHost(ctx context.Context, hostname string, resolve Lookup) ([]string, error) {
	if resolve == nil {
		resolve = DNS
	}

	bare := strings.TrimSuffix(strings.TrimPrefix(hostname, "["), "]")
	lowered := strings.ToLower(strings.TrimSuffix(bare, "."))
	if lowered == "localhost" || strings.HasSuffix(lowered, ".localhost") {
		return nil, ErrLoopback
	}

	addresses := []string{bare}
	if _, err := netip.ParseAddr(bare); err != nil {
		resolved, err := resolve(ctx, bare)
		if err != nil {
			return nil, ErrUnresolved
		}
		addresses = resolved
	}
	if len(addresses) == 0 {
		return nil, ErrUnresolved
	}
	for _, address := range addresses {
		if IsPrivateAddress(address) {
			return nil, ErrPrivate
		}
	}

	return addresses, nil
}

// LocationProbe is the status and the headers a location answered a one-byte
// probe with. A header is "" when the answer did not carry it.
type LocationProbe struct {
	Status        int
	ContentType   string
	ContentRange  string
	ContentLength string
}

// ProbeLocation fetches the first byte of a location over a connection to address.
type ProbeLocation func(ctx context.Context, locator string, address string, timeout time.Duration) (LocationProbe, error)

// ErrNotHTTPS reports a location the probe will not fetch.
var ErrNotHTTPS = errors.New("only https locations are probed")

// Probe fetches the first byte of an HTTPS location over a connection pinned to
// address, keeping the hostname for TLS verification, so the connection cannot
// follow a DNS answer that differs from the one the guard checked. Redirects
// are not followed and the body is discarded. The whole exchange is bounded by
// timeout.
func Probe(ctx context.Context, locator string, address string, timeout time.Duration) (LocationProbe, error) {
	return probe(ctx, locator, address, timeout, nil)
}

func probe(ctx context.Context, locator string, address string, timeout time.Duration, roots *tls.Config) (LocationProbe, error) {
	target, err := url.Parse(locator)
	if err != nil || target.Scheme != "https" {
		return LocationProbe{}, ErrNotHTTPS
	}
	pinned, err := netip.ParseAddr(address)
	if err != nil {
		return LocationProbe{}, ErrPrivate
	}

	port := target.Port()
	if port == "" {
		port = "443"
	}
	destination := net.JoinHostPort(pinned.String(), port)

	dialer := &net.Dialer{Timeout: timeout}
	transport := &http.Transport{
		// The probe goes straight to the checked address: no proxy, no lookup.
		Proxy: nil,
		DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, destination)
		},
		TLSClientConfig:       roots,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		DisableKeepAlives:     true,
		DisableCompression:    true,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return LocationProbe{}, err
	}
	request.Header.Set("Range", "bytes=0-0")
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("User-Agent", "")

	response, err := client.Do(request)
	if err != nil {
		return LocationProbe{}, err
	}
	// The body is never read: a location that ignores the range would send all of it.
	_ = response.Body.Close()

	return LocationProbe{
		Status:        response.StatusCode,
		ContentType:   strings.Join(response.Header.Values("Content-Type"), ", "),
		ContentRange:  strings.Join(response.Header.Values("Content-Range"), ", "),
		ContentLength: response.Header.Get("Content-Length"),
	}, nil
}

var mediaTypePattern = regexp.MustCompile(`^[a-z0-9!#$&^_.+-]{1,64}/[a-z0-9!#$&^_.+-]{1,64}$`)

// DisplayMediaType returns the bare media type of a Content-Type header, and
// false when there is none to show. Parameters are never shown: they are
// free-form text from a server the operator pointed Control at.
func DisplayMediaType(header string) (string, bool) {
	bare, _, _ := strings.Cut(header, ";")
	bare = strings.ToLower(strings.TrimSpace(bare))
	if !mediaTypePattern.MatchString(bare) {
		return "", false
	}

	return bare, true
}
