package adminapi

import (
	"context"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"shutter/internal/addressguard"
	"shutter/internal/adminwire"
	"shutter/internal/clock"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
)

const (
	// resolverTestTimeout bounds the probe of a resolved location.
	resolverTestTimeout = 5 * time.Second
	// resolverTestLifetime is how long a locator presigned for a test stays valid.
	resolverTestLifetime = 60 * time.Second
)

var (
	contentRangeTotal = regexp.MustCompile(`/(\d{1,16})$`)
	contentLength     = regexp.MustCompile(`^\d{1,16}$`)
)

// locatorHost is the host of a resolved locator as a URL parser reports it:
// lowercase, with a port only when it is not the scheme's default. The second
// result is the bare hostname, without a port.
func locatorHost(locator string) (host string, hostname string, err error) {
	parsed, err := url.Parse(locator)
	if err != nil {
		return "", "", err
	}

	host = strings.TrimSuffix(strings.ToLower(parsed.Host), ":443")

	return host, strings.ToLower(parsed.Hostname()), nil
}

// testResolver resolves a sample reference exactly as a request would and
// fetches its first byte. The location is reported by host only, so a
// presigned URL never lands on an admin page.
func (runtime Runtime) testResolver(ctx context.Context, space registry.SpaceRecord, resolverID string, reference []string) (adminwire.ResolverTestResult, error) {
	failed := func(message string) adminwire.ResolverTestResult {
		return adminwire.ResolverTestResult{Outcome: "failed", Message: message}
	}

	if runtime.Resolvers == nil {
		return failed("Resolver testing is not configured on this Control."), nil
	}

	now := runtime.Now
	if now == nil {
		now = clock.System
	}

	resolution, err := runtime.Resolvers.Resolve(ctx, resolvers.Input{
		Policy:     space.Policy,
		ResolverID: resolverID,
		Reference:  reference,
		Lifetime:   resolverTestLifetime,
		Now:        now(),
	})
	if err != nil {
		return adminwire.ResolverTestResult{}, err
	}
	switch resolution.Outcome {
	case resolvers.NotFound:
		return failed("The reference does not fit this resolver: wrong segment count, grammar, or value."), nil
	case resolvers.NotAllowed:
		return failed("The location is outside the allowed source origins."), nil
	case resolvers.ConfigurationError:
		return failed("The resolver has no usable credential."), nil
	case resolvers.Resolved:
	}

	host, hostname, err := locatorHost(resolution.Locator)
	if err != nil {
		return adminwire.ResolverTestResult{}, err
	}
	located := func(message string) adminwire.ResolverTestResult {
		result := failed(message)
		result.SourceID, result.Host = resolution.SourceID, host

		return result
	}

	addresses, err := addressguard.AssertPublicHost(ctx, hostname, runtime.AddressLookup)
	if err != nil {
		return located("The location resolves to a private or loopback address, which Control will not fetch."), nil
	}

	probe := runtime.ProbeLocation
	if probe == nil {
		probe = addressguard.Probe
	}
	// The connection goes to an address the guard accepted, never to a fresh DNS answer.
	response, err := probe(ctx, resolution.Locator, addresses[0], resolverTestTimeout)
	if err != nil {
		return located("The location could not be fetched within five seconds."), nil
	}

	status := response.Status
	result := located("The location answered " + strconv.Itoa(status) + ".")
	result.Status = &status
	if status == 200 || status == 206 {
		result.Outcome, result.Message = "ok", "The location answered with bytes."
	}
	if mediaType, shown := addressguard.DisplayMediaType(response.ContentType); shown {
		result.ContentType = mediaType
	}

	// A ranged answer names the whole object's length after the slash; a full
	// answer names it in Content-Length.
	length := response.ContentLength
	if total := contentRangeTotal.FindStringSubmatch(response.ContentRange); total != nil {
		length = total[1]
	}
	if contentLength.MatchString(length) {
		bytes := jsInteger(length)
		result.ContentLength = &bytes
	}

	return result, nil
}
