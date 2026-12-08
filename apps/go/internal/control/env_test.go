package control

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func lookupIn(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, set := values[name]

		return value, set
	}
}

func TestLoadEnvDefaults(t *testing.T) {
	env, err := LoadEnv(lookupIn(nil))
	if err != nil {
		t.Fatal(err)
	}

	want := Env{NodeEnv: "development", Port: 3000, S3Region: "auto"}
	if env != want {
		t.Errorf("defaults are %+v", env)
	}
}

func TestLoadEnvTreatsAnEmptyValueAsUnset(t *testing.T) {
	env, err := LoadEnv(lookupIn(map[string]string{
		"NODE_ENV": "", "PORT": "", "S3_REGION": "", "DATABASE_URL": "", "ADMIN_API_TOKEN": "",
	}))
	if err != nil {
		t.Fatal(err)
	}

	want := Env{NodeEnv: "development", Port: 3000, S3Region: "auto"}
	if env != want {
		t.Errorf("empty values gave %+v", env)
	}
}

func TestLoadEnvReadsEveryVariable(t *testing.T) {
	values := map[string]string{
		"NODE_ENV":                     "production",
		"PORT":                         "8080",
		"DATABASE_URL":                 "postgres://user:pass@db.internal:5432/shutter",
		"SHUTTER_ENCRYPTION_KEY":       "encryption-key",
		"EDGE_CONFIG_TOKEN":            "edge-config-token",
		"ADMIN_API_TOKEN":              "admin-api-token",
		"S3_ENDPOINT":                  "https://account.r2.cloudflarestorage.com",
		"S3_REGION":                    "weur",
		"S3_BUCKET":                    "bucket",
		"S3_ACCESS_KEY_ID":             "access-key-id",
		"S3_SECRET_ACCESS_KEY":         "secret-access-key",
		"CLOUDFLARE_ZONE_ID":           "zone",
		"CLOUDFLARE_CACHE_PURGE_TOKEN": "purge-token",
		"EDGE_BASE_URL":                "https://img.example.com",
		"ORIGIN_AUTH_TOKEN":            "origin-auth-token",
		"IMGPROXY_BASE_URL":            "http://shutter-imgproxy.railway.internal:8080",
		"IMGPROXY_KEY":                 "736563726574",
		"IMGPROXY_SALT":                "68656c6c6f",
		"IMGPROXY_SECRET":              "imgproxy-secret",
		"IMGPROXY_ALLOWED_SOURCES":     "https://sources.example.com/",
		"VIDEO_EXECUTOR_BASE_URL":      "http://shutter-executor-video.railway.internal:8080",
		"VIDEO_EXECUTOR_TOKEN":         "video-token",
		"PDF_EXECUTOR_BASE_URL":        "http://shutter-executor-pdf.railway.internal:8080",
		"PDF_EXECUTOR_TOKEN":           "pdf-token",
		"OTEL_EXPORTER_OTLP_LOGS_ALLOWED_ENDPOINTS": "https://logs.example.com/v1/logs",
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT":          "not a url, and still kept as written",
		"OTEL_EXPORTER_OTLP_LOGS_HEADERS":           "stream-name=default",
		"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL":          "http/json",
		"OTEL_EXPORTER_OTLP_LOGS_TIMEOUT":           "5000",
		"RAILWAY_GIT_COMMIT_SHA":                    "abc123",
		"RAILWAY_ENVIRONMENT_NAME":                  "production",
		"RAILWAY_REPLICA_ID":                        "replica",
		"RAILWAY_REPLICA_REGION":                    "europe-west4",
		"RAILWAY_DEPLOYMENT_ID":                     "deployment",
	}

	env, err := LoadEnv(lookupIn(values))
	if err != nil {
		t.Fatal(err)
	}

	want := Env{
		NodeEnv: "production", Port: 8080,
		DatabaseURL: values["DATABASE_URL"], ShutterEncryptionKey: "encryption-key",
		EdgeConfigToken: "edge-config-token", AdminAPIToken: "admin-api-token",
		S3Endpoint: values["S3_ENDPOINT"], S3Region: "weur", S3Bucket: "bucket",
		S3AccessKeyID: "access-key-id", S3SecretAccessKey: "secret-access-key",
		CloudflareZoneID: "zone", CloudflareCachePurgeToken: "purge-token",
		EdgeBaseURL: "https://img.example.com", OriginAuthToken: "origin-auth-token",
		ImgproxyBaseURL: values["IMGPROXY_BASE_URL"], ImgproxyKey: "736563726574", ImgproxySalt: "68656c6c6f",
		ImgproxySecret: "imgproxy-secret", ImgproxyAllowedSources: "https://sources.example.com/",
		VideoExecutorBaseURL: values["VIDEO_EXECUTOR_BASE_URL"], VideoExecutorToken: "video-token",
		PDFExecutorBaseURL: values["PDF_EXECUTOR_BASE_URL"], PDFExecutorToken: "pdf-token",
		OTLPLogsAllowedEndpoints: values["OTEL_EXPORTER_OTLP_LOGS_ALLOWED_ENDPOINTS"],
		OTLPLogsEndpoint:         values["OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"],
		OTLPLogsHeaders:          "stream-name=default", OTLPLogsProtocol: "http/json", OTLPLogsTimeout: "5000",
		RailwayGitCommitSHA: "abc123", RailwayEnvironmentName: "production", RailwayReplicaID: "replica",
		RailwayReplicaRegion: "europe-west4", RailwayDeploymentID: "deployment",
	}
	if env != want {
		t.Errorf("read %+v\nwant %+v", env, want)
	}

	// Every field of Env is read from some variable: none is left at its zero value here.
	fields := reflect.ValueOf(env)
	for index := range fields.NumField() {
		if fields.Field(index).IsZero() {
			t.Errorf("field %s was not read", fields.Type().Field(index).Name)
		}
	}
}

// The verdicts are zod's for `z.coerce.number().int().positive().max(65535)`.
func TestLoadEnvReadsThePortAsTheNodeServiceDid(t *testing.T) {
	valid := map[string]int{
		"8080": 8080, " 8080 ": 8080, "8080.0": 8080, "0x1F90": 8080, "8.08e3": 8080, "+8080": 8080,
		"1e2": 100, "0b11": 3, "0o17": 15, ".5e1": 5, "65535": 65535, "1": 1,
	}
	for raw, want := range valid {
		env, err := LoadEnv(lookupIn(map[string]string{"PORT": raw}))
		if err != nil || env.Port != want {
			t.Errorf("PORT %q read as %d (%v), want %d", raw, env.Port, err, want)
		}
	}

	for _, raw := range []string{"0", "-1", "65536", "abc", "80a", "Infinity", "1_000", "8080.5", "0x", "1e400", "NaN", "--1", "0x-1"} {
		if _, err := LoadEnv(lookupIn(map[string]string{"PORT": raw})); err == nil {
			t.Errorf("PORT %q was accepted", raw)
		}
	}
}

// The verdicts are zod's for `z.url()`, which asks the URL parser.
func TestLoadEnvChecksURLsAsTheNodeServiceDid(t *testing.T) {
	valid := map[string]string{
		"https://a.example":                             "https://a.example",
		"https://a.example/":                            "https://a.example/",
		" https://a.example/x ":                         "https://a.example/x",
		"postgres://u:p@h:5432/db":                      "postgres://u:p@h:5432/db",
		"postgresql://u:p%40ss@h/db?sslmode=require":    "postgresql://u:p%40ss@h/db?sslmode=require",
		"HTTP://EXAMPLE.com/a b":                        "HTTP://EXAMPLE.com/a b",
		"http:/a":                                       "http:/a",
		"http://[::1]:8080/":                            "http://[::1]:8080/",
		"http://shutter-imgproxy.railway.internal:8080": "http://shutter-imgproxy.railway.internal:8080",
		"a:":       "a:",
		"mailto:x": "mailto:x",
	}
	for raw, want := range valid {
		env, err := LoadEnv(lookupIn(map[string]string{"S3_ENDPOINT": raw}))
		if err != nil || env.S3Endpoint != want {
			t.Errorf("URL %q read as %q (%v), want %q", raw, env.S3Endpoint, err, want)
		}
	}

	for _, raw := range []string{"foo", "http://", "postgres://u:p@h:99999/db", "//a", "1a:b", "https://exa mple.com", "http://a:b/", "https://"} {
		if _, err := LoadEnv(lookupIn(map[string]string{"S3_ENDPOINT": raw})); err == nil {
			t.Errorf("URL %q was accepted", raw)
		}
	}
}

func TestLoadEnvNamesInvalidVariablesAndNeverTheirValues(t *testing.T) {
	_, err := LoadEnv(lookupIn(map[string]string{
		"PORT":              "sentinel-port",
		"NODE_ENV":          "sentinel-environment",
		"DATABASE_URL":      "sentinel-database-password",
		"S3_ENDPOINT":       "https://ok.example",
		"IMGPROXY_BASE_URL": "sentinel imgproxy",
	}))

	var invalid *EnvError
	if !errors.As(err, &invalid) {
		t.Fatalf("error is %v", err)
	}
	if !reflect.DeepEqual(invalid.Variables, []string{"DATABASE_URL", "IMGPROXY_BASE_URL", "NODE_ENV", "PORT"}) {
		t.Errorf("named %v", invalid.Variables)
	}
	if message := err.Error(); strings.Contains(message, "sentinel") ||
		message != "invalid environment variables: DATABASE_URL, IMGPROXY_BASE_URL, NODE_ENV, PORT" {
		t.Errorf("message %q", message)
	}
}
