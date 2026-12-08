package app

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"reflect"
	"regexp"
	"sync"
	"testing"

	"shutter/internal/dispatch"
	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

func expectMissing(t *testing.T, features Features, feature Feature, names ...string) {
	t.Helper()

	if names == nil {
		names = []string{}
	}
	if !reflect.DeepEqual(features[feature], names) {
		t.Errorf("%s is missing %v, want %v", feature, features[feature], names)
	}
}

func TestBuildResolvesEveryFeatureReadyFromAFullEnvironment(t *testing.T) {
	runtime := build(t, fullEnvironment, Dependencies{})

	for _, feature := range featureOrder {
		if !runtime.Features.Ready(feature) {
			t.Errorf("%s is not ready: %v", feature, runtime.Features[feature])
		}
	}
	if runtime.Jobs == nil || runtime.Jobs.Purge == nil {
		t.Fatal("the Job API or its Source Purge is not wired")
	}
	if runtime.Jobs.ExecutorToken(protocol.KindVideo) != token {
		t.Error("the video Executor token is not wired")
	}
	if runtime.Jobs.Lifecycle == nil || runtime.Jobs.Dispatch == nil || runtime.Jobs.Resolvers == nil || runtime.Jobs.Registry == nil {
		t.Error("the Job API is missing a dependency")
	}
	if runtime.Registry == nil || runtime.Admin.Registry == nil || runtime.Optimize.Registry == nil {
		t.Error("the Space Registry is not wired to every route family")
	}
	if runtime.Optimize.MasterStore == nil || runtime.Optimize.Resolvers == nil || runtime.Admin.Resolvers == nil {
		t.Error("the Master Store or the resolver service is not wired")
	}
	if runtime.Optimize.ImgproxyFetch == nil {
		t.Error("the imgproxy transport is not wired")
	}

	endpoint := runtime.Optimize.Imgproxy
	if endpoint == nil || endpoint.Origin != "http://imgproxy.internal:8080" ||
		!bytes.Equal(endpoint.Key, []byte("secret")) || !bytes.Equal(endpoint.Salt, []byte("hello")) ||
		endpoint.Authorization != "Bearer "+token {
		t.Errorf("imgproxy endpoint %+v", endpoint)
	}

	if runtime.Admin.Token() != token || runtime.Optimize.OriginAuthToken() != token {
		t.Error("a service token is not wired")
	}
	if runtime.Admin.MediaStoreSource() != "https://account.r2.cloudflarestorage.com/shutter-media" {
		t.Errorf("media store source %q", runtime.Admin.MediaStoreSource())
	}
	if runtime.Admin.EdgeBaseURL() != "https://edge.example.test" || runtime.Admin.EdgeRefresh == nil || runtime.Admin.Now == nil {
		t.Error("the admin runtime is missing a value")
	}

	if count, report := FeatureReport(runtime.Features); count != 0 || report != "" {
		t.Errorf("feature report %d %q", count, report)
	}
}

func TestBuildDisablesTheDatabaseBackedFeaturesWithoutDatabaseURL(t *testing.T) {
	runtime := build(t, without("DATABASE_URL"), Dependencies{})

	if runtime.Jobs != nil || runtime.Registry != nil || runtime.Admin.Registry != nil || runtime.Optimize.Registry != nil {
		t.Fatal("a database-backed dependency was built without a database")
	}
	if runtime.Admin.Resolvers != nil || runtime.Optimize.Resolvers != nil {
		t.Error("the resolver service was built without a registry")
	}
	for _, feature := range []Feature{FeatureSpaceRegistry, FeatureJobAPI, FeatureSourcePurge, FeatureEdgeConfig, FeatureAdminAPI} {
		expectMissing(t, runtime.Features, feature, "DATABASE_URL")
	}
	for _, feature := range []Feature{FeatureMasterStore, FeatureImgproxy, FeatureExecutorDispatch} {
		expectMissing(t, runtime.Features, feature)
	}

	count, report := FeatureReport(runtime.Features)
	const want = "spaceRegistry=DATABASE_URL jobApi=DATABASE_URL edgeConfig=DATABASE_URL adminApi=DATABASE_URL sourcePurge=DATABASE_URL"
	if count != 5 || report != want {
		t.Errorf("feature report %d %q", count, report)
	}
}

func TestBuildDoesNotBuildARegistryThatCouldNotOpenCapabilityKeys(t *testing.T) {
	runtime := build(t, without("SHUTTER_ENCRYPTION_KEY"), Dependencies{})

	if runtime.Registry != nil || runtime.Jobs != nil {
		t.Fatal("a registry was built without its encryption key")
	}
	for _, feature := range []Feature{FeatureSpaceRegistry, FeatureJobAPI, FeatureSourcePurge, FeatureEdgeConfig, FeatureAdminAPI} {
		expectMissing(t, runtime.Features, feature, "SHUTTER_ENCRYPTION_KEY")
	}
	expectMissing(t, runtime.Features, FeatureMasterStore)
}

func TestBuildNamesExactlyTheVariableThatWouldEnableSourcePurge(t *testing.T) {
	runtime := build(t, without("CLOUDFLARE_ZONE_ID"), Dependencies{})

	expectMissing(t, runtime.Features, FeatureSourcePurge, "CLOUDFLARE_ZONE_ID")
	if runtime.Jobs == nil {
		t.Fatal("the Job API disappeared with Source Purge")
	}
	if runtime.Jobs.Purge != nil {
		t.Error("Source Purge was wired without its zone")
	}
}

func TestBuildListsEveryMissingVariableOfAFeatureInTableOrder(t *testing.T) {
	runtime := build(t, map[string]string{}, Dependencies{})

	expectMissing(t, runtime.Features, FeatureSourcePurge,
		"DATABASE_URL", "SHUTTER_ENCRYPTION_KEY", "S3_ENDPOINT", "S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY",
		"S3_BUCKET", "CLOUDFLARE_ZONE_ID", "CLOUDFLARE_CACHE_PURGE_TOKEN", "EDGE_BASE_URL", "ORIGIN_AUTH_TOKEN")
	if count, _ := FeatureReport(runtime.Features); count != int64(len(featureOrder)) {
		t.Errorf("%d features reported not ready", count)
	}
	if runtime.Optimize.Imgproxy != nil || runtime.Optimize.ImgproxyFetch != nil || runtime.Optimize.MasterStore != nil {
		t.Error("an optimize dependency was built from an empty environment")
	}
}

// unconfiguredDispatch is the one event a dispatch to an Executor Control
// cannot wake logs.
func unconfiguredDispatch() emitted {
	attempts := int64(0)

	return emitted{telemetry.Error, protocol.Event{
		Event:       "control.dispatch.failed",
		Kind:        "pdf",
		Outcome:     "failed",
		FailureCode: "service_unavailable",
		Count:       &attempts,
		ErrorType:   "ExecutorNotConfigured",
	}}
}

func expectUnconfiguredDispatch(t *testing.T, logger *recordingLogger) {
	t.Helper()

	eventually(t, "the dispatch failure", func() bool { return len(logger.all()) > 0 })
	if events := logger.all(); !reflect.DeepEqual(events, []emitted{unconfiguredDispatch()}) {
		t.Errorf("events %+v", events)
	}
}

func TestBuildKeepsTheJobAPIButDisablesDispatchForAnUnconfiguredExecutor(t *testing.T) {
	logger := &recordingLogger{}
	runtime := build(t, without("PDF_EXECUTOR_TOKEN"), Dependencies{Logger: logger})

	expectMissing(t, runtime.Features, FeatureExecutorDispatch, "PDF_EXECUTOR_TOKEN")
	if runtime.Jobs.ExecutorToken(protocol.KindPDF) != "" || runtime.Jobs.ExecutorToken(protocol.KindVideo) != token {
		t.Error("the Executor tokens do not follow the environment")
	}

	runtime.Jobs.Dispatch.Dispatch(protocol.KindPDF)
	expectUnconfiguredDispatch(t, logger)
}

func TestBuildAuthenticatesAnExecutorByItsTokenEvenWhenControlCannotWakeIt(t *testing.T) {
	// Executors poll Control for work; a token without a wake URL must still
	// pass claim authentication.
	logger := &recordingLogger{}
	runtime := build(t, without("PDF_EXECUTOR_BASE_URL"), Dependencies{Logger: logger})

	expectMissing(t, runtime.Features, FeatureExecutorDispatch, "PDF_EXECUTOR_BASE_URL")
	if runtime.Jobs.ExecutorToken(protocol.KindPDF) != token {
		t.Error("the PDF Executor token was dropped with its wake URL")
	}

	runtime.Jobs.Dispatch.Dispatch(protocol.KindPDF)
	expectUnconfiguredDispatch(t, logger)
}

func TestBuildDrainsAConfiguredExecutorThroughTheInjectedWakeRequest(t *testing.T) {
	type wake struct{ url, token string }

	var mutex sync.Mutex
	wakes := []wake{}
	answers := []string{`{"result":"processed"}`, `{"result":"idle"}`}
	runtime := build(t, fullEnvironment, Dependencies{
		WakeRequest: func(_ context.Context, wakeURL string, wakeToken string) (dispatch.WakeReply, error) {
			mutex.Lock()
			defer mutex.Unlock()

			body := answers[min(len(wakes), len(answers)-1)]
			wakes = append(wakes, wake{wakeURL, wakeToken})

			return dispatch.WakeReply{Status: 200, Body: body}, nil
		},
	})

	runtime.Jobs.Dispatch.Dispatch(protocol.KindVideo)
	eventually(t, "two wakes", func() bool {
		mutex.Lock()
		defer mutex.Unlock()

		return len(wakes) >= 2
	})
	runtime.drains.Wait()

	const target = "http://video.internal:3000/internal/v1/run-once"
	if !reflect.DeepEqual(wakes, []wake{{target, token}, {target, token}}) {
		t.Errorf("wakes %+v", wakes)
	}
}

func TestBuildFailsTheBootOnASuppliedButMalformedValue(t *testing.T) {
	cases := []struct {
		name        string
		environment map[string]string
		variable    string
	}{
		{"an encryption key that is not a key", with(map[string]string{"SHUTTER_ENCRYPTION_KEY": "not-hex"}), "SHUTTER_ENCRYPTION_KEY"},
		{"a database URL that is not Postgres", with(map[string]string{"DATABASE_URL": "https://not-a-database.example"}), "DATABASE_URL"},
		// A bad value fails the boot even when its feature stays disabled anyway.
		{"a bad key with nothing else set", map[string]string{"SHUTTER_ENCRYPTION_KEY": "not-hex"}, "SHUTTER_ENCRYPTION_KEY"},
		// imgproxy is decoded at boot, not on the first optimization.
		{"an imgproxy key that is not hex", with(map[string]string{"IMGPROXY_KEY": "not-hex"}), "IMGPROXY_KEY"},
		{"an imgproxy secret that is short", with(map[string]string{"IMGPROXY_SECRET": "short"}), "IMGPROXY_SECRET"},
		{"a Media Store endpoint that is not HTTP", with(map[string]string{"S3_ENDPOINT": "ftp://store.example"}), "S3_ENDPOINT"},
		{"an Edge that is not HTTP", with(map[string]string{"EDGE_BASE_URL": "ftp://edge.example"}), "EDGE_BASE_URL"},
	}
	for _, testCase := range cases {
		_, err := Build(loadEnv(t, testCase.environment), Dependencies{Logger: &recordingLogger{}})

		var refused *ConfigError
		if !errors.As(err, &refused) || refused.Variable != testCase.variable {
			t.Errorf("%s: got %v, want a refusal of %s", testCase.name, err, testCase.variable)

			continue
		}
		if !regexp.MustCompile("^" + testCase.variable + " is set but not usable: ").MatchString(err.Error()) {
			t.Errorf("%s: message %q", testCase.name, err.Error())
		}
		// The message states the rule; it never repeats the value.
		for _, value := range []string{"not-hex", "short", "not-a-database", "store.example", "edge.example"} {
			if bytes.Contains([]byte(err.Error()), []byte(value)) {
				t.Errorf("%s: the message repeats the value: %q", testCase.name, err.Error())
			}
		}
	}
}

func TestBuildRequiresALogger(t *testing.T) {
	if _, err := Build(loadEnv(t, fullEnvironment), Dependencies{}); err == nil {
		t.Fatal("a runtime was built without a logger")
	}
}

func TestCloseIsSafeOnARuntimeWhosePoolNeverConnected(t *testing.T) {
	for _, environment := range []map[string]string{fullEnvironment, {}} {
		runtime, err := Build(loadEnv(t, environment), Dependencies{Logger: &recordingLogger{}})
		if err != nil {
			t.Fatal(err)
		}
		// A runtime without the Job API has no recovery to start.
		stop := runtime.StartRecovery()
		stop()
		if err := runtime.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
		if err := runtime.Close(); err != nil {
			t.Errorf("second close: %v", err)
		}
	}
}

func TestTheMediaStoreAndPurgeClientsTakeNoProxyFromTheEnvironment(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid:3128")
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:3128")

	transport, ok := directClient().Transport.(*http.Transport)
	if !ok {
		t.Fatal("the client does not carry its own transport")
	}
	// net/http's default transport would send both of these through the proxy.
	if transport.Proxy != nil {
		t.Error("the transport reads a proxy from the process environment")
	}
	if transport == http.DefaultTransport {
		t.Error("the client changed the transport every other package shares")
	}
}
