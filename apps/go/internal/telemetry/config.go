package telemetry

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Environment holds the variables the logger reads, each "" when unset. An
// empty variable is an unset one, as everywhere in Control's configuration.
type Environment struct {
	// NodeEnv names the deployment environment when Railway does not.
	NodeEnv string
	// OTLPAllowedEndpoints lists the approved export endpoints, comma-separated.
	OTLPAllowedEndpoints string
	OTLPEndpoint         string
	OTLPHeaders          string
	OTLPProtocol         string
	OTLPTimeout          string

	RailwayDeploymentID    string
	RailwayEnvironmentName string
	RailwayGitCommitSHA    string
	RailwayReplicaID       string
	RailwayReplicaRegion   string
}

// ReadEnvironment reads the logger's variables through lookup, which returns ""
// for a variable that is not set.
func ReadEnvironment(lookup func(name string) string) Environment {
	return Environment{
		NodeEnv:                lookup("NODE_ENV"),
		OTLPAllowedEndpoints:   lookup("OTEL_EXPORTER_OTLP_LOGS_ALLOWED_ENDPOINTS"),
		OTLPEndpoint:           lookup("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"),
		OTLPHeaders:            lookup("OTEL_EXPORTER_OTLP_LOGS_HEADERS"),
		OTLPProtocol:           lookup("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL"),
		OTLPTimeout:            lookup("OTEL_EXPORTER_OTLP_LOGS_TIMEOUT"),
		RailwayDeploymentID:    lookup("RAILWAY_DEPLOYMENT_ID"),
		RailwayEnvironmentName: lookup("RAILWAY_ENVIRONMENT_NAME"),
		RailwayGitCommitSHA:    lookup("RAILWAY_GIT_COMMIT_SHA"),
		RailwayReplicaID:       lookup("RAILWAY_REPLICA_ID"),
		RailwayReplicaRegion:   lookup("RAILWAY_REPLICA_REGION"),
	}
}

// Header is one HTTP header of an export request.
type Header struct {
	Name  string
	Value string
}

// OTLPConfig is an approved OTLP/HTTP log export destination.
type OTLPConfig struct {
	// Endpoint is the normalized URL exports are posted to.
	Endpoint string
	// Headers carry the destination's credentials.
	Headers []Header
	// Timeout bounds one export.
	Timeout time.Duration
}

// OpenObserveLogStream is the only stream Control may write to.
const OpenObserveLogStream = "default"

// MaxExportTimeout is the longest one export may take, whatever the environment asks for.
const MaxExportTimeout = 5 * time.Second

// ErrOTLPConfig reports export configuration that cannot be used. It says
// nothing about which value was wrong, because several of them are secrets.
var ErrOTLPConfig = errors.New("the OTLP log export configuration is not valid")

var (
	headerNamePattern   = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
	basicAuthPattern    = regexp.MustCompile(`^Basic [A-Za-z0-9+/]+={0,2}$`)
	timeoutPattern      = regexp.MustCompile(`^[1-9][0-9]*$`)
	endpointPathPattern = regexp.MustCompile(`^[A-Za-z0-9._~/-]*$`)
	endpointHostPattern = regexp.MustCompile(`^[a-z0-9._-]+$`)
	endsInNumberPattern = regexp.MustCompile(`(?:^|\.)(?:[0-9]+|0x[0-9a-f]*)\.?$`)
)

// maxSafeTimeoutDigits is the length of the largest integer JavaScript's Number carries exactly.
const maxSafeTimeoutDigits = 16

// decodeURIComponent decodes percent escapes the way JavaScript does: a
// malformed escape or a sequence that is not UTF-8 is an error.
func decodeURIComponent(value string) (string, bool) {
	decoded, err := url.PathUnescape(value)
	if err != nil || !utf8.ValidString(decoded) {
		return "", false
	}

	return decoded, true
}

func parseHeaders(value string) ([]Header, bool) {
	if strings.TrimSpace(value) == "" {
		return nil, false
	}

	headers := []Header{}
	seen := map[string]struct{}{}
	for _, entry := range strings.Split(value, ",") {
		separator := strings.IndexByte(entry, '=')
		if separator <= 0 {
			return nil, false
		}

		name, nameDecoded := decodeURIComponent(strings.TrimSpace(entry[:separator]))
		headerValue, valueDecoded := decodeURIComponent(strings.TrimSpace(entry[separator+1:]))
		normalized := strings.ToLower(name)
		_, repeated := seen[normalized]
		if !nameDecoded || !valueDecoded || repeated ||
			!headerNamePattern.MatchString(name) || strings.ContainsAny(headerValue, "\r\n") {
			return nil, false
		}

		seen[normalized] = struct{}{}
		headers = append(headers, Header{Name: name, Value: headerValue})
	}

	return headers, true
}

// endpointHost returns a URL host in the form a browser serializes it, or false
// for one this port cannot be sure to read the way a browser does.
func endpointHost(parsed *url.URL) (string, bool) {
	host := strings.ToLower(parsed.Hostname())
	if strings.HasPrefix(parsed.Host, "[") {
		address, err := netip.ParseAddr(host)
		if err != nil || !address.Is6() || address.Is4In6() || address.Zone() != "" {
			return "", false
		}

		return "[" + address.String() + "]", true
	}
	if !endpointHostPattern.MatchString(host) {
		return "", false
	}
	if endsInNumberPattern.MatchString(host) {
		address, err := netip.ParseAddr(host)
		if err != nil || !address.Is4() {
			return "", false
		}
	}

	return host, true
}

// normalizedEndpoint returns an export endpoint as a browser would serialize
// it, so the configured endpoint and the approved ones compare as URLs rather
// than as text. It accepts a strict subset of what the WHATWG URL parser
// accepts: an http(s) URL without credentials, query, or fragment, whose path
// needs no normalization. Anything else is refused, which fails closed.
func normalizedEndpoint(value string) (string, bool) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Opaque != "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(value, "#") {
		return "", false
	}

	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}

	host, ok := endpointHost(parsed)
	if !ok {
		return "", false
	}
	port := parsed.Port()
	if port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return "", false
		}
		port = strconv.FormatUint(number, 10)
	}
	if port != "" && !(scheme == "http" && port == "80") && !(scheme == "https" && port == "443") {
		host += ":" + port
	}

	path := parsed.EscapedPath()
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") || !endpointPathPattern.MatchString(path) {
		return "", false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return "", false
		}
	}

	return scheme + "://" + host + path, true
}

func validOpenObserveHeaders(headers []Header) bool {
	if len(headers) != 2 {
		return false
	}

	values := map[string]string{}
	for _, header := range headers {
		values[strings.ToLower(header.Name)] = header.Value
	}

	return values["stream-name"] == OpenObserveLogStream && basicAuthPattern.MatchString(values["authorization"])
}

func exportTimeout(value string) (time.Duration, bool) {
	if value == "" {
		return MaxExportTimeout, true
	}
	if !timeoutPattern.MatchString(value) {
		return 0, false
	}
	if len(value) > maxSafeTimeoutDigits {
		return 0, false
	}

	millis, err := strconv.ParseInt(value, 10, 64)
	if err != nil || millis > 1<<53-1 {
		return 0, false
	}

	return min(time.Duration(millis)*time.Millisecond, MaxExportTimeout), true
}

// approvedEndpoints reads the approved endpoints from the environment. They
// are deployment configuration rather than a committed constant, but they stay
// a separate variable from the endpoint itself: pinning only works if
// redirecting exports requires changing two independently sealed values. An
// absent or empty allowlist approves nothing and fails closed.
func approvedEndpoints(environment Environment) ([]string, bool) {
	if strings.TrimSpace(environment.OTLPAllowedEndpoints) == "" {
		return nil, false
	}

	approved := []string{}
	for _, entry := range strings.Split(environment.OTLPAllowedEndpoints, ",") {
		if trimmed := strings.TrimSpace(entry); trimmed != "" {
			approved = append(approved, trimmed)
		}
	}

	return approved, true
}

// ReadOTLPConfig reads the export destination. It returns nil, with a nil
// error, when no endpoint is configured, and ErrOTLPConfig when one is
// configured but may not be used: an unsupported protocol, an endpoint that is
// not approved, or headers that are not exactly the OpenObserve pair.
// allowedEndpoints replaces the environment's allowlist when it is not nil.
func ReadOTLPConfig(environment Environment, allowedEndpoints []string) (*OTLPConfig, error) {
	if environment.OTLPEndpoint == "" {
		return nil, nil
	}
	if environment.OTLPProtocol != "" && environment.OTLPProtocol != "http/json" {
		return nil, ErrOTLPConfig
	}
	if allowedEndpoints == nil {
		approved, ok := approvedEndpoints(environment)
		if !ok {
			return nil, ErrOTLPConfig
		}
		allowedEndpoints = approved
	}

	endpoint, ok := normalizedEndpoint(environment.OTLPEndpoint)
	if !ok {
		return nil, ErrOTLPConfig
	}
	allowed := false
	for _, candidate := range allowedEndpoints {
		normalized, ok := normalizedEndpoint(candidate)
		if !ok {
			return nil, ErrOTLPConfig
		}
		if normalized == endpoint {
			allowed = true
		}
	}
	if !allowed {
		return nil, ErrOTLPConfig
	}

	headers, ok := parseHeaders(environment.OTLPHeaders)
	if !ok || !validOpenObserveHeaders(headers) {
		return nil, ErrOTLPConfig
	}
	timeout, ok := exportTimeout(environment.OTLPTimeout)
	if !ok {
		return nil, ErrOTLPConfig
	}

	return &OTLPConfig{Endpoint: endpoint, Headers: headers, Timeout: timeout}, nil
}
