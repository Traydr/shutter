package control

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Env is Control's configuration, read once at boot. A variable that is unset
// or empty is the empty string here: the two mean the same thing everywhere.
// It holds every variable the Node service read except the two that exist only
// for Node tooling: `npm_package_version` and `TEST_POSTGRES_URL`.
type Env struct {
	// NodeEnv is `development`, `test`, or `production`; `development` when unset.
	NodeEnv string
	// Port is where Control listens; 3000 when unset.
	Port int

	DatabaseURL          string
	ShutterEncryptionKey string
	EdgeConfigToken      string
	AdminAPIToken        string

	S3Endpoint string
	// S3Region is `auto` when unset.
	S3Region          string
	S3Bucket          string
	S3AccessKeyID     string
	S3SecretAccessKey string

	CloudflareZoneID          string
	CloudflareCachePurgeToken string
	EdgeBaseURL               string
	OriginAuthToken           string

	ImgproxyBaseURL        string
	ImgproxyKey            string
	ImgproxySalt           string
	ImgproxySecret         string
	ImgproxyAllowedSources string

	VideoExecutorBaseURL string
	VideoExecutorToken   string
	PDFExecutorBaseURL   string
	PDFExecutorToken     string

	// The OTLP settings are kept as written. A bad one is a logging
	// configuration error, reported on stdout, and never stops the service.
	OTLPLogsAllowedEndpoints string
	OTLPLogsEndpoint         string
	OTLPLogsHeaders          string
	OTLPLogsProtocol         string
	OTLPLogsTimeout          string

	RailwayGitCommitSHA    string
	RailwayEnvironmentName string
	RailwayReplicaID       string
	RailwayReplicaRegion   string
	RailwayDeploymentID    string
}

// EnvError names the variables whose values Control cannot use. It never
// carries a value: most of them are secrets.
type EnvError struct {
	Variables []string
}

func (err *EnvError) Error() string {
	return "invalid environment variables: " + strings.Join(err.Variables, ", ")
}

// jsWhitespace reports the characters JavaScript's String.prototype.trim removes.
func jsWhitespace(r rune) bool {
	return r == 0xFEFF || unicode.IsSpace(r)
}

var (
	urlScheme     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
	decimalNumber = regexp.MustCompile(`^[+-]?(?:\d+\.?\d*(?:[eE][+-]?\d+)?|\.\d+(?:[eE][+-]?\d+)?)$`)
)

var specialSchemes = map[string]bool{"http": true, "https": true, "ws": true, "wss": true, "ftp": true}

// forbiddenInHost are the characters no URL host may hold.
const forbiddenInHost = " #/<>?@[\\]^|"

func validPort(port string) bool {
	if port == "" {
		return true
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}

	number, err := strconv.ParseUint(port, 10, 32)

	return err == nil && number <= 65535
}

func validAuthority(authority string, special bool) bool {
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}

	host, port := authority, ""
	if strings.HasPrefix(authority, "[") {
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return false
		}
		host, port = authority[:end+1], strings.TrimPrefix(authority[end+1:], ":")
		if authority[end+1:] != "" && !strings.HasPrefix(authority[end+1:], ":") {
			return false
		}
	} else {
		if colon := strings.LastIndexByte(authority, ':'); colon >= 0 {
			host, port = authority[:colon], authority[colon+1:]
		}
		if strings.ContainsAny(host, forbiddenInHost) || special && strings.ContainsRune(host, '%') {
			return false
		}
	}
	if special && host == "" {
		return false
	}

	return validPort(port)
}

// parseURLValue checks that a value is an absolute URL, the way the Node
// service did with the URL parser, and returns it trimmed. The check is the
// parser's outline, not all of it: a scheme, a host where the scheme needs one,
// and a usable port. Whatever consumes the URL parses it in full.
func parseURLValue(raw string) (string, bool) {
	value := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}

		return r
	}, strings.TrimFunc(raw, jsWhitespace))

	scheme := urlScheme.FindString(value)
	if scheme == "" {
		return "", false
	}

	rest := value[len(scheme):]
	special := specialSchemes[strings.ToLower(strings.TrimSuffix(scheme, ":"))]
	switch {
	case special:
		rest = strings.TrimLeft(rest, "/\\")
	case strings.HasPrefix(rest, "//"):
		rest = rest[2:]
	default:
		// An opaque path, such as `mailto:x`: any text is a URL.
		return value, true
	}

	authority := rest
	terminators := "/?#"
	if special {
		terminators = "/\\?#"
	}
	if end := strings.IndexAny(rest, terminators); end >= 0 {
		authority = rest[:end]
	}
	if !validAuthority(authority, special) {
		return "", false
	}

	return value, true
}

// parseNumber reads text as JavaScript's Number() does.
func parseNumber(raw string) (float64, bool) {
	text := strings.TrimFunc(raw, jsWhitespace)
	if text == "" {
		return 0, true
	}

	if len(text) > 2 && text[0] == '0' {
		base := 0
		switch text[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			number, err := strconv.ParseUint(text[2:], base, 64)
			if err != nil || strings.ContainsAny(text[2:], "_+-") {
				return 0, false
			}

			return float64(number), true
		}
	}

	switch text {
	case "Infinity", "+Infinity":
		return math.Inf(1), true
	case "-Infinity":
		return math.Inf(-1), true
	}
	if !decimalNumber.MatchString(text) {
		return 0, false
	}

	number, err := strconv.ParseFloat(text, 64)
	if err != nil && math.IsInf(number, 0) {
		return number, true
	}

	return number, err == nil
}

func parsePort(raw string) (int, bool) {
	number, ok := parseNumber(raw)
	if !ok || number != math.Trunc(number) || number <= 0 || number > 65535 {
		return 0, false
	}

	return int(number), true
}

// LoadEnv reads Control's configuration through lookup, which reports a
// variable's value and whether it is set; pass os.LookupEnv. The error is an
// *EnvError naming every variable whose value cannot be used.
func LoadEnv(lookup func(name string) (string, bool)) (Env, error) {
	invalid := []string{}
	text := func(name string) string {
		value, _ := lookup(name)

		return value
	}
	url := func(name string) string {
		raw := text(name)
		if raw == "" {
			return ""
		}

		value, ok := parseURLValue(raw)
		if !ok {
			invalid = append(invalid, name)
		}

		return value
	}

	env := Env{
		NodeEnv: text("NODE_ENV"),
		Port:    3000,

		DatabaseURL:          url("DATABASE_URL"),
		ShutterEncryptionKey: text("SHUTTER_ENCRYPTION_KEY"),
		EdgeConfigToken:      text("EDGE_CONFIG_TOKEN"),
		AdminAPIToken:        text("ADMIN_API_TOKEN"),

		S3Endpoint:        url("S3_ENDPOINT"),
		S3Region:          text("S3_REGION"),
		S3Bucket:          text("S3_BUCKET"),
		S3AccessKeyID:     text("S3_ACCESS_KEY_ID"),
		S3SecretAccessKey: text("S3_SECRET_ACCESS_KEY"),

		CloudflareZoneID:          text("CLOUDFLARE_ZONE_ID"),
		CloudflareCachePurgeToken: text("CLOUDFLARE_CACHE_PURGE_TOKEN"),
		EdgeBaseURL:               url("EDGE_BASE_URL"),
		OriginAuthToken:           text("ORIGIN_AUTH_TOKEN"),

		ImgproxyBaseURL:        url("IMGPROXY_BASE_URL"),
		ImgproxyKey:            text("IMGPROXY_KEY"),
		ImgproxySalt:           text("IMGPROXY_SALT"),
		ImgproxySecret:         text("IMGPROXY_SECRET"),
		ImgproxyAllowedSources: text("IMGPROXY_ALLOWED_SOURCES"),

		VideoExecutorBaseURL: url("VIDEO_EXECUTOR_BASE_URL"),
		VideoExecutorToken:   text("VIDEO_EXECUTOR_TOKEN"),
		PDFExecutorBaseURL:   url("PDF_EXECUTOR_BASE_URL"),
		PDFExecutorToken:     text("PDF_EXECUTOR_TOKEN"),

		OTLPLogsAllowedEndpoints: text("OTEL_EXPORTER_OTLP_LOGS_ALLOWED_ENDPOINTS"),
		OTLPLogsEndpoint:         text("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"),
		OTLPLogsHeaders:          text("OTEL_EXPORTER_OTLP_LOGS_HEADERS"),
		OTLPLogsProtocol:         text("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL"),
		OTLPLogsTimeout:          text("OTEL_EXPORTER_OTLP_LOGS_TIMEOUT"),

		RailwayGitCommitSHA:    text("RAILWAY_GIT_COMMIT_SHA"),
		RailwayEnvironmentName: text("RAILWAY_ENVIRONMENT_NAME"),
		RailwayReplicaID:       text("RAILWAY_REPLICA_ID"),
		RailwayReplicaRegion:   text("RAILWAY_REPLICA_REGION"),
		RailwayDeploymentID:    text("RAILWAY_DEPLOYMENT_ID"),
	}

	switch env.NodeEnv {
	case "":
		env.NodeEnv = "development"
	case "development", "test", "production":
	default:
		invalid = append(invalid, "NODE_ENV")
	}

	if raw := text("PORT"); raw != "" {
		port, ok := parsePort(raw)
		if !ok {
			invalid = append(invalid, "PORT")
		}
		env.Port = port
	}
	if env.S3Region == "" {
		env.S3Region = "auto"
	}

	if len(invalid) > 0 {
		sort.Strings(invalid)

		return Env{}, &EnvError{Variables: invalid}
	}

	return env, nil
}
