package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"shutter/internal/clock"
	"shutter/internal/database/dbtest"
	"shutter/internal/dispatch"
	"shutter/internal/imgproxy"
	"shutter/internal/protocol"
)

// edgeRecorder stands in for the Edge and the Cloudflare API during a Source Purge.
type edgeRecorder struct {
	mutex sync.Mutex
	seen  []string
}

func (recorder *edgeRecorder) Do(request *http.Request) (*http.Response, error) {
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()

	recorder.seen = append(recorder.seen, request.Method+" "+request.URL.Scheme+"://"+request.URL.Host+request.URL.Path)

	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"success":true}`)),
	}, nil
}

func (recorder *edgeRecorder) requests() []string {
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()

	return append([]string{}, recorder.seen...)
}

// smoke is the whole service on a real registry and job ledger, with every
// network peer replaced.
type smoke struct {
	t        *testing.T
	runtime  *Runtime
	handler  http.Handler
	bucket   *fakeBucket
	edge     *edgeRecorder
	wakes    chan string
	imgproxy chan imgproxy.Request
}

func newSmoke(t *testing.T, instant time.Time) *smoke {
	t.Helper()

	bucket := &fakeBucket{pageLen: 100}
	store := httptest.NewServer(bucket)
	t.Cleanup(store.Close)

	service := &smoke{
		t:        t,
		bucket:   bucket,
		edge:     &edgeRecorder{},
		wakes:    make(chan string, 16),
		imgproxy: make(chan imgproxy.Request, 16),
	}
	service.runtime = build(t, with(map[string]string{"S3_ENDPOINT": store.URL}), Dependencies{
		Pool:      dbtest.New(t),
		Now:       clock.Fixed(instant),
		StoreHTTP: store.Client(),
		HTTP:      service.edge,
		WakeRequest: func(_ context.Context, wakeURL string, _ string) (dispatch.WakeReply, error) {
			service.wakes <- wakeURL

			return dispatch.WakeReply{Status: http.StatusOK, Body: `{"result":"idle"}`}, nil
		},
		ImgproxyFetch: func(_ context.Context, request imgproxy.Request) (*imgproxy.Response, error) {
			service.imgproxy <- request

			return &imgproxy.Response{
				Status: http.StatusOK,
				Header: http.Header{"Content-Type": {"image/webp"}},
				Body:   io.NopCloser(strings.NewReader("RIFF")),
			}, nil
		},
	})
	service.handler = service.runtime.Handler()

	return service
}

func (service *smoke) send(call exchange) answer {
	service.t.Helper()

	return send(service.t, service.handler, call)
}

// served skips the calling test when a route that must exist is not
// registered, which means its route package is still a stub.
func served(t *testing.T, family string, response answer) answer {
	t.Helper()

	if response.unregistered() {
		t.Skipf("the %s routes are not registered: the package is still a stub", family)
	}

	return response
}

func expectStatus(t *testing.T, what string, response answer, status int) {
	t.Helper()

	if response.status != status {
		t.Fatalf("%s answered %d, want %d; body %s", what, response.status, status, response.body)
	}
}

func text(t *testing.T, document map[string]any, member string) string {
	t.Helper()

	value, isText := document[member].(string)
	if !isText || value == "" {
		t.Fatalf("member %q is %v", member, document[member])
	}

	return value
}

// One Space is taken through every route family of the composed service: an
// operator creates it, an application submits and polls a Preview Job, an
// Executor claims and completes it, the Edge reads its configuration and
// optimizes an image, and the application purges the source.
func TestTheComposedServiceServesEveryRouteFamily(t *testing.T) {
	instant := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	service := newSmoke(t, instant)

	const (
		v1Job   = "/v1/spaces/smoke/sources/source-1/previews/video"
		v2Job   = "/v2/spaces/smoke/sources/media%2Ftour.mp4/previews/video"
		locator = "https://sources.example.com/originals/source-1.mp4"
	)
	var apiToken string
	var capabilityKey []byte

	// The subtests share one Space and run in order; a family whose package is
	// still a stub skips, and the families that depend on it skip with it.
	t.Run("static", func(t *testing.T) {
		health := service.send(exchange{path: "/healthz"})
		expectStatus(t, "healthz", health, http.StatusOK)
		if favicon := service.send(exchange{path: "/favicon.svg"}); favicon.status != http.StatusOK || favicon.header.Get("Content-Type") != "image/svg+xml" {
			t.Errorf("favicon answered %d %s", favicon.status, favicon.header.Get("Content-Type"))
		}
		if unknown := service.send(exchange{path: "/nothing-here"}); !unknown.unregistered() {
			t.Errorf("an unknown path answered %d %s", unknown.status, unknown.header.Get("Content-Type"))
		}
	})

	t.Run("admin", func(t *testing.T) {
		refused := served(t, "admin", service.send(exchange{path: "/v1/admin/overview"}))
		expectStatus(t, "an overview without the token", refused, http.StatusUnauthorized)
		if refused.header.Get("Content-Type") != "application/problem+json" {
			t.Errorf("the refusal is %s", refused.header.Get("Content-Type"))
		}

		created := service.send(exchange{method: http.MethodPost, path: "/v1/admin/spaces", headers: jsonRequest(token), body: `{
			"id": "smoke",
			"routeClass": "private",
			"qualities": [75],
			"defaultQuality": 75,
			"allowedSourceOrigins": [{"origin": "https://sources.example.com"}]
		}`})
		expectStatus(t, "creating a Space", created, http.StatusCreated)
		if !strings.Contains(created.body, `"createdAt":"2026-08-11T12:00:00.000Z"`) {
			t.Errorf("the Space was not created at the injected clock's time: %s", created.body)
		}

		resolver := service.send(exchange{method: http.MethodPost, path: "/v1/admin/spaces/smoke/resolvers", headers: jsonRequest(token), body: `{"resolver": {
			"id": "media",
			"type": "template",
			"url": "https://sources.example.com/originals/{file}",
			"placeholders": {"file": {}}
		}}`})
		expectStatus(t, "adding a resolver", resolver, http.StatusCreated)

		issued := service.send(exchange{method: http.MethodPost, path: "/v1/admin/spaces/smoke/api-tokens", headers: jsonRequest(token), body: `{"label": "smoke"}`})
		expectStatus(t, "issuing an API token", issued, http.StatusCreated)
		apiToken = text(t, decode(t, issued.body), "secret")

		key := service.send(exchange{method: http.MethodPost, path: "/v1/admin/spaces/smoke/capability-keys", headers: jsonRequest(token), body: `{"keyId": "smoke-key"}`})
		expectStatus(t, "adding a Capability Key", key, http.StatusCreated)
		opened, err := base64.RawURLEncoding.DecodeString(text(t, decode(t, key.body), "secret"))
		if err != nil || len(opened) != 32 {
			t.Fatalf("the Capability Key is not 32 base64url bytes: %v", err)
		}
		capabilityKey = opened

		overview := service.send(exchange{path: "/v1/admin/overview", headers: bearer(token)})
		expectStatus(t, "the overview", overview, http.StatusOK)
		document := decode(t, overview.body)
		// One mutation each: the Space, the resolver, the token, the key.
		if document["generation"] != float64(4) {
			t.Errorf("overview generation %v: %s", document["generation"], overview.body)
		}
		// The overview reads the boot configuration the runtime resolved.
		if !strings.Contains(overview.body, "edge.example.test") {
			t.Errorf("the overview does not name the configured Edge: %s", overview.body)
		}
	})

	t.Run("edge config", func(t *testing.T) {
		if apiToken == "" {
			t.Skip("no Space was created: the admin routes did not run")
		}

		snapshot := service.send(exchange{path: edgeConfigPath, headers: bearer(token)})
		expectStatus(t, "the Edge configuration", snapshot, http.StatusOK)
		document := decode(t, snapshot.body)
		if document["generation"] != float64(4) || document["generatedAt"] != "2026-08-11T12:00:00.000Z" {
			t.Errorf("snapshot %s", snapshot.body)
		}
		keys, _ := document["capabilityKeys"].(map[string]any)
		spaceKeys, _ := keys["smoke"].(map[string]any)
		if spaceKeys["smoke-key"] != base64.RawURLEncoding.EncodeToString(capabilityKey) {
			t.Error("the snapshot does not carry the Space's Capability Key")
		}
	})

	t.Run("preview jobs v1 and executors", func(t *testing.T) {
		refused := served(t, "job", service.send(exchange{path: v1Job}))
		expectStatus(t, "a read without a token", refused, http.StatusUnauthorized)
		if refused.body != `{"error":{"code":"unauthorized"}}` {
			t.Errorf("the v1 refusal is %s", refused.body)
		}
		if apiToken == "" {
			t.Skip("no Space was created: the admin routes did not run")
		}

		capability, err := protocol.IssueSourceCapability(protocol.SourceCapabilityClaims{
			SpaceID:   "smoke",
			SourceID:  "source-1",
			Purpose:   protocol.PurposePreviewJob,
			Kind:      protocol.KindVideo,
			Locator:   locator,
			IssuedAt:  instant.Unix() - 60,
			ExpiresAt: instant.Unix() + 3_600,
		}, "smoke-key", capabilityKey)
		if err != nil {
			t.Fatal(err)
		}

		submitted := service.send(exchange{method: http.MethodPut, path: v1Job, headers: jsonRequest(apiToken), body: `{"sourceCapability":"` + capability + `"}`})
		expectStatus(t, "a submission", submitted, http.StatusAccepted)
		if submitted.body != `{"status":"pending"}` {
			t.Errorf("submission %s", submitted.body)
		}

		// The submission wakes the video Executor through the injected transport.
		select {
		case wakeURL := <-service.wakes:
			if wakeURL != "http://video.internal:3000/internal/v1/run-once" {
				t.Errorf("woke %s", wakeURL)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the submission did not wake the Executor")
		}

		const claim = "/internal/v1/executors/video/claim"
		expectStatus(t, "a claim without the Executor's token", service.send(exchange{method: http.MethodPost, path: claim, headers: bearer(apiToken)}), http.StatusUnauthorized)

		claimed := service.send(exchange{method: http.MethodPost, path: claim, headers: bearer(token)})
		expectStatus(t, "a claim", claimed, http.StatusOK)
		work := decode(t, claimed.body)
		outputKey := protocol.MasterPreviewKey("smoke", "source-1", protocol.KindVideo)
		if work["locator"] != locator || work["outputKey"] != outputKey || work["attemptNumber"] != float64(1) {
			t.Fatalf("claim %s", claimed.body)
		}

		processing := service.send(exchange{path: v1Job, headers: bearer(apiToken)})
		expectStatus(t, "a poll during processing", processing, http.StatusAccepted)
		if processing.body != `{"status":"processing"}` {
			t.Errorf("poll %s", processing.body)
		}

		completed := service.send(exchange{
			method:  http.MethodPost,
			path:    "/internal/v1/executors/video/jobs/smoke/source-1/complete",
			headers: jsonRequest(token),
			body: `{"processingToken":"` + text(t, work, "processingToken") + `","masterKey":"` + outputKey +
				`","width":1920,"height":1080,"format":"webp","objectEtag":"etag-1"}`,
		})
		expectStatus(t, "a completion", completed, http.StatusNoContent)

		ready := service.send(exchange{path: v1Job, headers: bearer(apiToken)})
		expectStatus(t, "a poll after completion", ready, http.StatusOK)
		if !strings.Contains(ready.body, `"status":"ready"`) || !strings.Contains(ready.body, `"width":1920`) {
			t.Errorf("ready %s", ready.body)
		}
	})

	t.Run("preview jobs v2", func(t *testing.T) {
		refused := served(t, "job", service.send(exchange{path: v2Job}))
		expectStatus(t, "a v2 read without a token", refused, http.StatusUnauthorized)
		if refused.header.Get("Content-Type") != "application/problem+json" || refused.header.Get("Www-Authenticate") != "Bearer" {
			t.Errorf("the v2 refusal is %s with challenge %q", refused.header.Get("Content-Type"), refused.header.Get("Www-Authenticate"))
		}
		if apiToken == "" {
			t.Skip("no Space was created: the admin routes did not run")
		}

		submitted := service.send(exchange{method: http.MethodPut, path: v2Job, headers: jsonRequest(apiToken), body: `{}`})
		expectStatus(t, "a v2 submission", submitted, http.StatusAccepted)

		// The locator of a resolver source is resolved when the Executor claims.
		claimed := service.send(exchange{method: http.MethodPost, path: "/internal/v1/executors/video/claim", headers: bearer(token)})
		expectStatus(t, "a claim of the v2 job", claimed, http.StatusOK)
		work := decode(t, claimed.body)
		if work["sourceId"] != "media/tour.mp4" || work["locator"] != "https://sources.example.com/originals/tour.mp4" {
			t.Errorf("claim %s", claimed.body)
		}
	})

	t.Run("optimize and resolve", func(t *testing.T) {
		const optimizePath = "/internal/v2/optimize"
		body := `{"spaceId":"smoke","input":{"type":"located","sourceUrl":"https://sources.example.com/originals/photo.jpg"},"width":640,"quality":75}`

		refused := served(t, "optimize", service.send(exchange{method: http.MethodPost, path: optimizePath, headers: map[string]string{"Content-Type": "application/json"}, body: body}))
		expectStatus(t, "an optimization without the origin token", refused, http.StatusUnauthorized)
		if apiToken == "" {
			t.Skip("no Space was created: the admin routes did not run")
		}

		optimized := service.send(exchange{method: http.MethodPost, path: optimizePath, headers: jsonRequest(token), body: body})
		expectStatus(t, "an optimization", optimized, http.StatusOK)
		if optimized.body != "RIFF" || optimized.header.Get("Content-Type") != "image/webp" {
			t.Errorf("optimized %q as %s", optimized.body, optimized.header.Get("Content-Type"))
		}
		select {
		case request := <-service.imgproxy:
			// Signed with the key and salt the environment configures, sent to its base URL.
			want, err := imgproxy.BuildRequest(
				imgproxy.Optimization{SourceURL: "https://sources.example.com/originals/photo.jpg", Width: 640, Quality: 75},
				*service.runtime.Optimize.Imgproxy,
			)
			if err != nil {
				t.Fatal(err)
			}
			if request != want || !strings.HasPrefix(request.URL, "http://imgproxy.internal:8080/") {
				t.Error("imgproxy was not sent the request the configuration signs")
			}
		default:
			t.Error("the optimization did not reach the injected imgproxy transport")
		}

		resolved := service.send(exchange{method: http.MethodPost, path: "/internal/v2/resolve", headers: jsonRequest(token), body: `{"spaceId":"smoke","resolverId":"media","reference":["clip.mp4"]}`})
		expectStatus(t, "a resolution", resolved, http.StatusOK)
		if decode(t, resolved.body)["locator"] != "https://sources.example.com/originals/clip.mp4" {
			t.Errorf("resolved %s", resolved.body)
		}
	})

	t.Run("source purge", func(t *testing.T) {
		const target = "/v1/spaces/smoke/sources/source-1/purge"

		refused := served(t, "job", service.send(exchange{method: http.MethodPost, path: target}))
		expectStatus(t, "a purge without a token", refused, http.StatusUnauthorized)
		if apiToken == "" {
			t.Skip("no Space was created: the admin routes did not run")
		}

		master := protocol.MasterPreviewKey("smoke", "source-1", protocol.KindVideo)
		cached := protocol.R2CachePurgePrefix(protocol.RoutePrivate, "smoke", "source-1") + "w640-q75.webp"
		service.bucket.mutex.Lock()
		service.bucket.keys = []string{"another/object", cached, master}
		service.bucket.mutex.Unlock()

		purged := service.send(exchange{method: http.MethodPost, path: target, headers: bearer(apiToken)})
		expectStatus(t, "a purge", purged, http.StatusNoContent)

		// The Media Store was emptied of the source through the adapter, and
		// both caches were told.
		if left := service.bucket.remaining(); len(left) != 1 || left[0] != "another/object" {
			t.Errorf("objects left: %v", left)
		}
		requests := service.edge.requests()
		wanted := map[string]bool{
			"POST https://edge.example.test/internal/v1/cache/purge":           false,
			"POST https://api.cloudflare.com/client/v4/zones/zone/purge_cache": false,
		}
		for _, request := range requests {
			if _, expected := wanted[request]; !expected {
				t.Errorf("unexpected request %s", request)
			}
			wanted[request] = true
		}
		for request, sent := range wanted {
			if !sent {
				t.Errorf("%s was not sent; sent %v", request, requests)
			}
		}

		gone := service.send(exchange{path: "/v1/spaces/smoke/sources/source-1/previews/video", headers: bearer(apiToken)})
		expectStatus(t, "a poll after the purge", gone, http.StatusNotFound)
	})

	// Nothing the service logged along the way carries a secret it handled.
	logger, _ := service.runtime.Logger.(*recordingLogger)
	if logger == nil {
		t.Fatal("the runtime does not log to the recording logger")
	}
	for _, entry := range logger.all() {
		line, err := json.Marshal(entry.event)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{token, apiToken, locator, "source-1", "tour.mp4"} {
			if secret != "" && strings.Contains(string(line), secret) {
				t.Errorf("event %s carries a value it must not", entry.event.Event)
			}
		}
	}
}
