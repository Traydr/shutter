package addressguard

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPrivateAddresses(t *testing.T) {
	private := []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "172.31.255.255", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "0.0.0.0", "224.0.0.1", "255.255.255.255",
		"::1", "::", "fd00::1", "fc00::1", "fe80::1", "febf::1", "ff02::1",
		"::ffff:127.0.0.1", "::ffff:7f00:1", "::FFFF:A9FE:A9FE", "::127.0.0.1", "::a00:1",
		// Spellings of loopback and of a mapped private address that are not canonical.
		"0:0:0:0:0:0:0:1", "0:0:0:0:0:ffff:0a00:0001",
		"fe80::1%eth0",
		"not-an-ip", "", "010.0.0.1", "1.2.3",
	}
	for _, address := range private {
		if !IsPrivateAddress(address) {
			t.Errorf("%q is treated as public", address)
		}
	}

	public := []string{
		"93.184.216.34", "172.32.0.1", "172.15.255.255", "100.63.255.255", "100.128.0.1", "223.255.255.255",
		"2606:2800:220:1:248:1893:25c8:1946", "::ffff:5db8:d822", "fec0::1",
	}
	for _, address := range public {
		if IsPrivateAddress(address) {
			t.Errorf("%q is treated as private", address)
		}
	}
}

func answering(addresses ...string) Lookup {
	return func(context.Context, string) ([]string, error) { return addresses, nil }
}

func TestAssertPublicHostRefusesLoopbackNamesPrivateLiteralsAndNamesResolvingToPrivateAddresses(t *testing.T) {
	ctx := context.Background()
	refused := []struct {
		host    string
		resolve Lookup
		want    error
	}{
		{"localhost", answering(), ErrLoopback},
		{"api.LOCALHOST", answering("93.184.216.34"), ErrLoopback},
		{"localhost.", answering("93.184.216.34"), ErrLoopback},
		{"127.0.0.1", answering(), ErrPrivate},
		{"[::1]", answering(), ErrPrivate},
		{"objects.example.test", answering("93.184.216.34", "10.0.0.5"), ErrPrivate},
		{"nowhere.example.test", answering(), ErrUnresolved},
		{"broken.example.test", func(context.Context, string) ([]string, error) {
			return nil, errors.New("lookup broken.example.test: no such host")
		}, ErrUnresolved},
	}
	for _, test := range refused {
		if _, err := AssertPublicHost(ctx, test.host, test.resolve); err != test.want {
			t.Errorf("%s: got %v, want %v", test.host, err, test.want)
		}
	}

	accepted, err := AssertPublicHost(ctx, "objects.example.test", answering("93.184.216.34"))
	if err != nil || len(accepted) != 1 || accepted[0] != "93.184.216.34" {
		t.Fatalf("got %v, %v", accepted, err)
	}

	asked := false
	literal, err := AssertPublicHost(ctx, "[2606:2800::1]", func(context.Context, string) ([]string, error) {
		asked = true

		return nil, nil
	})
	if err != nil || asked || len(literal) != 1 || literal[0] != "2606:2800::1" {
		t.Fatalf("a literal: got %v, %v, asked=%v", literal, err, asked)
	}
}

func TestDisplayMediaTypeShowsOnlyABareWellFormedMediaType(t *testing.T) {
	shown := map[string]string{
		`image/jpeg; source="https://secret.example/x?sig=1"`: "image/jpeg",
		"Video/MP4": "video/mp4",
	}
	for header, want := range shown {
		if got, ok := DisplayMediaType(header); !ok || got != want {
			t.Errorf("%q: got %q, %v", header, got, ok)
		}
	}
	for _, header := range []string{"not a type", ""} {
		if got, ok := DisplayMediaType(header); ok {
			t.Errorf("%q: showed %q", header, got)
		}
	}
}

// probeServer is an HTTPS server whose certificate names example.com, reached
// only by pinning the connection to its loopback address.
func probeServer(t *testing.T, handler http.HandlerFunc) (port string, roots *tls.Config) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)

	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	return address.Port(), &tls.Config{RootCAs: pool}
}

func TestProbePinsTheConnectionAndKeepsTheHostnameForTLS(t *testing.T) {
	var host, rangeHeader, encoding, userAgent atomic.Value
	port, roots := probeServer(t, func(response http.ResponseWriter, request *http.Request) {
		host.Store(request.Host)
		rangeHeader.Store(request.Header.Get("Range"))
		encoding.Store(request.Header.Get("Accept-Encoding"))
		userAgent.Store(request.Header.Get("User-Agent"))
		response.Header().Set("Content-Type", "image/jpeg; charset=binary")
		response.Header().Set("Content-Range", "bytes 0-0/1234")
		response.Header().Set("Content-Length", "1")
		response.WriteHeader(http.StatusPartialContent)
		_, _ = response.Write([]byte("x"))
	})

	// example.com is never resolved: the connection goes to the pinned address,
	// and the certificate is verified against the name in the location.
	answered, err := probe(context.Background(), "https://example.com:"+port+"/object?X-Amz-Signature=abc", "127.0.0.1", 5*time.Second, roots)
	if err != nil {
		t.Fatal(err)
	}
	want := LocationProbe{Status: 206, ContentType: "image/jpeg; charset=binary", ContentRange: "bytes 0-0/1234", ContentLength: "1"}
	if answered != want {
		t.Fatalf("got %+v", answered)
	}
	if host.Load() != "example.com:"+port || rangeHeader.Load() != "bytes=0-0" || encoding.Load() != "identity" || userAgent.Load() != "" {
		t.Fatalf("request: host %q, range %q, accept-encoding %q, user-agent %q", host.Load(), rangeHeader.Load(), encoding.Load(), userAgent.Load())
	}

	// A name the certificate does not cover fails verification even though the
	// pinned address answers.
	if _, err := probe(context.Background(), "https://other.example.net:"+port+"/object", "127.0.0.1", 5*time.Second, roots); err == nil {
		t.Fatal("a certificate for another name was accepted")
	}
}

func TestProbeDoesNotFollowRedirectsOrReadTheBody(t *testing.T) {
	var requests atomic.Int32
	port, roots := probeServer(t, func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.URL.Path == "/moved" {
			http.Redirect(response, request, "/elsewhere", http.StatusFound)

			return
		}
		// A location that ignores the range and streams without end.
		response.WriteHeader(http.StatusOK)
		flusher := response.(http.Flusher)
		for request.Context().Err() == nil {
			if _, err := response.Write([]byte(strings.Repeat("x", 4096))); err != nil {
				return
			}
			flusher.Flush()
		}
	})

	moved, err := probe(context.Background(), "https://example.com:"+port+"/moved", "127.0.0.1", 5*time.Second, roots)
	if err != nil || moved.Status != http.StatusFound {
		t.Fatalf("got %+v, %v", moved, err)
	}

	started := time.Now()
	endless, err := probe(context.Background(), "https://example.com:"+port+"/endless", "127.0.0.1", 5*time.Second, roots)
	if err != nil || endless.Status != http.StatusOK || endless.ContentType == "" && endless.ContentLength != "" {
		t.Fatalf("got %+v, %v", endless, err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatal("the probe read an endless body")
	}
	if requests.Load() != 2 {
		t.Fatalf("the server saw %d requests", requests.Load())
	}
}

func TestProbeTimesOutAndRefusesWhatItCannotFetch(t *testing.T) {
	release := make(chan struct{})
	port, roots := probeServer(t, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)

	started := time.Now()
	if _, err := probe(context.Background(), "https://example.com:"+port+"/slow", "127.0.0.1", 100*time.Millisecond, roots); err == nil {
		t.Fatal("a location that never answered was reported")
	}
	if time.Since(started) > 3*time.Second {
		t.Fatal("the probe outlived its timeout")
	}

	if _, err := Probe(context.Background(), "http://example.com/object", "93.184.216.34", time.Second); !errors.Is(err, ErrNotHTTPS) {
		t.Fatalf("http: got %v", err)
	}
	if _, err := Probe(context.Background(), "https://example.com/object", "not-an-address", time.Second); !errors.Is(err, ErrPrivate) {
		t.Fatalf("an unparseable address: got %v", err)
	}
}

func TestProbeConnectsToThePinnedAddressNotTheNamedHost(t *testing.T) {
	// The location names a port nothing listens on at its own address family;
	// the pin decides where the connection goes.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	connected := make(chan struct{}, 1)
	go func() {
		connection, err := listener.Accept()
		if err == nil {
			connected <- struct{}{}
			_ = connection.Close()
		}
	}()

	_, port, _ := net.SplitHostPort(listener.Addr().String())
	_, _ = probe(context.Background(), "https://public.example.test:"+port+"/object", "127.0.0.1", time.Second, nil)

	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("the probe did not connect to the pinned address")
	}
}
