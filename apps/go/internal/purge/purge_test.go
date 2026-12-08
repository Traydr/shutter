package purge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"shutter/internal/jobs"
	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

const (
	edgeToken = "oooooooooooooooooooooooooooooooo"
	zoneToken = "cloudflare-token"
)

type logEntry struct {
	level telemetry.Level
	event protocol.Event
}

type recordingLogger struct {
	mu      sync.Mutex
	entries []logEntry
}

func (logger *recordingLogger) Emit(level telemetry.Level, event protocol.Event) {
	logger.mu.Lock()
	defer logger.mu.Unlock()

	logger.entries = append(logger.entries, logEntry{level: level, event: event})
}

func (logger *recordingLogger) Shutdown(context.Context) error { return nil }

func (logger *recordingLogger) recorded() []logEntry {
	logger.mu.Lock()
	defer logger.mu.Unlock()

	return append([]logEntry(nil), logger.entries...)
}

// ledger is an in-memory job ledger: it deletes a source's jobs and holds the
// source exclusively, one "connection" per holder, while the purge runs.
type ledger struct {
	mu          sync.Mutex
	jobs        map[jobs.SourceIdentity]int64
	invalidated []jobs.SourceIdentity
	holders     int
	peakHolders int
	locks       map[jobs.SourceIdentity]*sync.Mutex
}

func newLedger() *ledger {
	return &ledger{jobs: map[jobs.SourceIdentity]int64{}, locks: map[jobs.SourceIdentity]*sync.Mutex{}}
}

func (fake *ledger) WithInvalidatedSource(
	ctx context.Context, source jobs.SourceIdentity, whileExclusive func(ctx context.Context) error,
) (int64, error) {
	fake.mu.Lock()
	lock, known := fake.locks[source]
	if !known {
		lock = &sync.Mutex{}
		fake.locks[source] = lock
	}
	fake.holders++
	fake.peakHolders = max(fake.peakHolders, fake.holders)
	fake.mu.Unlock()

	defer func() {
		fake.mu.Lock()
		fake.holders--
		fake.mu.Unlock()
	}()

	lock.Lock()
	defer lock.Unlock()

	fake.mu.Lock()
	deleted := fake.jobs[source]
	delete(fake.jobs, source)
	fake.invalidated = append(fake.invalidated, source)
	fake.mu.Unlock()

	return deleted, whileExclusive(ctx)
}

func (fake *ledger) holding() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return fake.holders
}

// store is a media store answered by two functions, recording every call.
type store struct {
	mu        sync.Mutex
	list      func(ctx context.Context, prefix string, continuation string) (ObjectPage, error)
	remove    func(ctx context.Context, keys []string) error
	listed    []string
	deleted   [][]string
	deadlines []time.Duration
	events    *events
}

type events struct {
	mu    sync.Mutex
	names []string
}

func (log *events) add(name string) {
	if log == nil {
		return
	}
	log.mu.Lock()
	defer log.mu.Unlock()

	log.names = append(log.names, name)
}

func (log *events) all() []string {
	log.mu.Lock()
	defer log.mu.Unlock()

	return append([]string(nil), log.names...)
}

func remaining(ctx context.Context) time.Duration {
	deadline, bounded := ctx.Deadline()
	if !bounded {
		return -1
	}

	return time.Until(deadline)
}

func (fake *store) List(ctx context.Context, prefix string, continuation string) (ObjectPage, error) {
	fake.mu.Lock()
	fake.listed = append(fake.listed, prefix)
	fake.deadlines = append(fake.deadlines, remaining(ctx))
	fake.mu.Unlock()
	fake.events.add("list")

	if fake.list == nil {
		return ObjectPage{}, nil
	}

	return fake.list(ctx, prefix, continuation)
}

func (fake *store) Delete(ctx context.Context, keys []string) error {
	fake.mu.Lock()
	fake.deleted = append(fake.deleted, keys)
	fake.deadlines = append(fake.deadlines, remaining(ctx))
	fake.mu.Unlock()
	fake.events.add("delete")

	if fake.remove == nil {
		return nil
	}

	return fake.remove(ctx, keys)
}

func (fake *store) prefixes() []string {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	listed := append([]string(nil), fake.listed...)
	slices.Sort(listed)

	return listed
}

// purgeRequest is what an edge purge endpoint received.
type purgeRequest struct {
	method        string
	path          string
	authorization string
	contentType   string
	tags          []string
}

// endpoint is an httptest server that records purge requests and answers each
// with the next status and body; the last one answers every later request.
type endpoint struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []purgeRequest
	replies  []reply
	events   *events
	name     string
}

type reply struct {
	status int
	body   string
}

func newEndpoint(t *testing.T, name string, log *events, replies ...reply) *endpoint {
	t.Helper()

	target := &endpoint{replies: replies, events: log, name: name}
	target.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body tagsBody
		_ = json.NewDecoder(request.Body).Decode(&body)

		target.mu.Lock()
		target.requests = append(target.requests, purgeRequest{
			method:        request.Method,
			path:          request.URL.Path,
			authorization: request.Header.Get("Authorization"),
			contentType:   request.Header.Get("Content-Type"),
			tags:          body.Tags,
		})
		answer := target.replies[min(len(target.requests), len(target.replies))-1]
		target.mu.Unlock()
		target.events.add(target.name)

		writer.WriteHeader(answer.status)
		_, _ = io.WriteString(writer, answer.body)
	}))
	t.Cleanup(target.server.Close)

	return target
}

func (target *endpoint) received() []purgeRequest {
	target.mu.Lock()
	defer target.mu.Unlock()

	return append([]purgeRequest(nil), target.requests...)
}

// deadlineClient records how long each request may still take, then sends it.
type deadlineClient struct {
	mu        sync.Mutex
	deadlines []time.Duration
}

func (client *deadlineClient) Do(request *http.Request) (*http.Response, error) {
	client.mu.Lock()
	client.deadlines = append(client.deadlines, remaining(request.Context()))
	client.mu.Unlock()

	return http.DefaultClient.Do(request)
}

type fixture struct {
	logger *recordingLogger
	ledger *ledger
	store  *store
	edge   *endpoint
	zone   *endpoint
	client *deadlineClient
	events *events
	purge  *SourcePurge
}

var (
	workerPurged = reply{status: http.StatusNoContent}
	zonePurged   = reply{status: http.StatusOK, body: `{"success":true,"errors":[],"result":{"id":"zone-id"}}`}
)

func newFixture(t *testing.T, edgeReplies []reply, zoneReplies []reply) *fixture {
	t.Helper()

	log := &events{}
	built := &fixture{
		logger: &recordingLogger{},
		ledger: newLedger(),
		store:  &store{events: log},
		edge:   newEndpoint(t, "worker", log, edgeReplies...),
		zone:   newEndpoint(t, "tag", log, zoneReplies...),
		client: &deadlineClient{},
		events: log,
	}

	purge, err := New(Config{
		Logger:             built.logger,
		Lifecycle:          built.ledger,
		Store:              built.store,
		CloudflareZoneID:   "zone-id",
		CloudflareAPIToken: zoneToken,
		EdgeBaseURL:        built.edge.server.URL,
		EdgeAuthToken:      edgeToken,
		HTTP:               built.client,
		CloudflareAPI:      built.zone.server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	built.purge = purge

	return built
}

func withinStepTimeout(left time.Duration) bool {
	return left > 0 && left <= StepTimeout
}

func TestPurgeDeletesStoredMediaAndPurgesTheSourcesCacheTag(t *testing.T) {
	built := newFixture(t, []reply{workerPurged}, []reply{zonePurged})
	source := Source{SpaceID: "example-public", SourceID: "source/one", RouteClass: protocol.RoutePublic}
	identity := jobs.SourceIdentity{SpaceID: source.SpaceID, SourceID: source.SourceID}
	built.ledger.jobs[identity] = 1

	cachePrefix := protocol.R2CachePurgePrefix(protocol.RoutePublic, "example-public", "source/one")
	masterPrefix := protocol.MasterPurgePrefix("example-public", "source/one")
	tag := protocol.SourceCacheTag("example-public", "source/one")
	built.store.list = func(_ context.Context, prefix string, continuation string) (ObjectPage, error) {
		switch {
		case prefix == cachePrefix && continuation == "":
			return ObjectPage{Keys: []string{cachePrefix + "one.webp"}, Truncated: true, NextContinuation: "next"}, nil
		case prefix == cachePrefix && continuation == "next":
			return ObjectPage{Keys: []string{cachePrefix + "two.webp"}}, nil
		case prefix == masterPrefix && continuation == "":
			return ObjectPage{Keys: []string{masterPrefix + "video.webp"}}, nil
		}

		return ObjectPage{}, errors.New("unexpected listing")
	}

	if err := built.purge.Purge(context.Background(), source); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(built.ledger.invalidated, []jobs.SourceIdentity{identity}) || len(built.ledger.jobs) != 0 {
		t.Fatalf("invalidated %v, jobs left %v", built.ledger.invalidated, built.ledger.jobs)
	}

	// Only the Space's own route-class prefix can hold optimized images.
	wantListed := []string{cachePrefix, cachePrefix, masterPrefix}
	slices.Sort(wantListed)
	if got := built.store.prefixes(); !reflect.DeepEqual(got, wantListed) {
		t.Fatalf("listed %v, want %v", got, wantListed)
	}

	deleted := []string{}
	for _, keys := range built.store.deleted {
		deleted = append(deleted, keys...)
	}
	slices.Sort(deleted)
	wantDeleted := []string{cachePrefix + "one.webp", cachePrefix + "two.webp", masterPrefix + "video.webp"}
	slices.Sort(wantDeleted)
	if len(built.store.deleted) != 3 || !reflect.DeepEqual(deleted, wantDeleted) {
		t.Fatalf("deleted %v, want %v", built.store.deleted, wantDeleted)
	}

	// Every media store request finished before either edge purge started.
	order := built.events.all()
	if len(order) != 8 {
		t.Fatalf("steps %v", order)
	}
	for _, step := range order[:6] {
		if step != "list" && step != "delete" {
			t.Fatalf("an edge purge started before the media store was clear: %v", order)
		}
	}
	last := order[6:]
	slices.Sort(last)
	if !reflect.DeepEqual(last, []string{"tag", "worker"}) {
		t.Fatalf("steps %v", order)
	}

	wantEdge := []purgeRequest{{
		method: "POST", path: "/internal/v1/cache/purge", authorization: "Bearer " + edgeToken,
		contentType: "application/json", tags: []string{tag},
	}}
	if got := built.edge.received(); !reflect.DeepEqual(got, wantEdge) {
		t.Fatalf("the Edge received %+v, want %+v", got, wantEdge)
	}
	wantZone := []purgeRequest{{
		method: "POST", path: "/client/v4/zones/zone-id/purge_cache", authorization: "Bearer " + zoneToken,
		contentType: "application/json", tags: []string{tag},
	}}
	if got := built.zone.received(); !reflect.DeepEqual(got, wantZone) {
		t.Fatalf("Cloudflare received %+v, want %+v", got, wantZone)
	}

	// Every step carries its own timeout.
	deadlines := append(append([]time.Duration(nil), built.store.deadlines...), built.client.deadlines...)
	if len(deadlines) != 8 {
		t.Fatalf("%d steps carried a deadline", len(deadlines))
	}
	for _, left := range deadlines {
		if !withinStepTimeout(left) {
			t.Fatalf("a step had %v left", left)
		}
	}

	wantLog := []logEntry{{telemetry.Info, protocol.Event{
		Event:      "control.purge.completed",
		SourceHash: protocol.SourceFingerprint("example-public", "source/one"),
		Outcome:    "ready",
	}}}
	if got := built.logger.recorded(); !reflect.DeepEqual(got, wantLog) {
		t.Fatalf("logged %+v, want %+v", got, wantLog)
	}
}

func TestPurgeUsesTheProductionCloudflareAPIAndEncodesTheZone(t *testing.T) {
	purge, err := New(Config{
		Logger: &recordingLogger{}, Lifecycle: newLedger(), Store: &store{}, HTTP: http.DefaultClient,
		CloudflareZoneID: "zone/../id", EdgeBaseURL: "https://edge.shutter.test/nested?x=1",
	})
	if err != nil {
		t.Fatal(err)
	}

	if want := "https://api.cloudflare.com/client/v4/zones/zone%2F..%2Fid/purge_cache"; purge.zoneURL != want {
		t.Fatalf("zone URL = %q, want %q", purge.zoneURL, want)
	}
	if want := "https://edge.shutter.test/internal/v1/cache/purge"; purge.edgeURL != want {
		t.Fatalf("edge URL = %q, want %q", purge.edgeURL, want)
	}
}

func TestNewRefusesAnEdgeBaseURLItCannotRead(t *testing.T) {
	for _, base := range []string{"", "edge.shutter.test", "ftp://edge.shutter.test", "https://"} {
		_, err := New(Config{
			Logger: &recordingLogger{}, Lifecycle: newLedger(), Store: &store{}, HTTP: http.DefaultClient,
			EdgeBaseURL: base,
		})
		if err == nil {
			t.Errorf("New accepted the Edge base URL %q", base)
		}
	}
}

func TestPurgeListsThePrivateCachePrefixForAPrivateSpace(t *testing.T) {
	built := newFixture(t, []reply{workerPurged}, []reply{zonePurged})

	err := built.purge.Purge(context.Background(), Source{
		SpaceID: "example-private", SourceID: "source", RouteClass: protocol.RoutePrivate,
	})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		protocol.R2CachePurgePrefix(protocol.RoutePrivate, "example-private", "source"),
		protocol.MasterPurgePrefix("example-private", "source"),
	}
	slices.Sort(want)
	if got := built.store.prefixes(); !reflect.DeepEqual(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
	if len(built.store.deleted) != 0 {
		t.Fatalf("deleted %v from an empty store", built.store.deleted)
	}
}

var privateSource = Source{SpaceID: "example-private", SourceID: "source", RouteClass: protocol.RoutePrivate}

func TestPurgeStopsBeforeTheEdgePurgesWhenTheMediaStoreFails(t *testing.T) {
	stages := map[string]struct {
		configure func(*store)
		want      error
	}{
		"a refused deletion": {
			configure: func(fake *store) {
				fake.list = func(context.Context, string, string) (ObjectPage, error) {
					return ObjectPage{Keys: []string{"object"}}, nil
				}
				fake.remove = func(context.Context, []string) error { return errors.New("InternalError") }
			},
			want: ErrDeletionFailed,
		},
		"a listing that is truncated without a continuation": {
			configure: func(fake *store) {
				fake.list = func(context.Context, string, string) (ObjectPage, error) {
					return ObjectPage{Truncated: true}, nil
				}
			},
			want: ErrListingFailed,
		},
		"a failed listing": {
			configure: func(fake *store) {
				fake.list = func(context.Context, string, string) (ObjectPage, error) {
					return ObjectPage{}, errListing
				}
			},
			want: errListing,
		},
	}

	for name, stage := range stages {
		t.Run(name, func(t *testing.T) {
			built := newFixture(t, []reply{workerPurged}, []reply{zonePurged})
			stage.configure(built.store)

			err := built.purge.Purge(context.Background(), privateSource)

			if !errors.Is(err, stage.want) {
				t.Fatalf("err = %v, want %v", err, stage.want)
			}
			if len(built.edge.received())+len(built.zone.received()) != 0 {
				t.Fatal("an edge purge ran after the media store failed")
			}

			wantLog := []logEntry{{telemetry.Error, protocol.Event{
				Event:       "control.purge.failed",
				SourceHash:  protocol.SourceFingerprint("example-private", "source"),
				Outcome:     "failed",
				FailureCode: "service_unavailable",
			}}}
			if got := built.logger.recorded(); !reflect.DeepEqual(got, wantLog) {
				t.Fatalf("logged %+v, want %+v", got, wantLog)
			}
		})
	}
}

var errListing = errors.New("media store unavailable")

func TestPurgeFailsWhenAnEdgePurgeFailsAndStillRunsTheOther(t *testing.T) {
	cases := map[string]struct {
		edge reply
		zone reply
		want error
	}{
		"the Worker cache purge is refused":     {reply{status: 503}, zonePurged, ErrWorkerPurge},
		"Cloudflare reports no success":         {workerPurged, reply{200, `{"success":false}`}, ErrCacheTagPurge},
		"Cloudflare refuses the purge":          {workerPurged, reply{403, `{"success":true}`}, ErrCacheTagPurge},
		"Cloudflare answers with something odd": {workerPurged, reply{200, `<html>`}, ErrCacheTagPurge},
		"success is not the literal true":       {workerPurged, reply{200, `{"success":"true"}`}, ErrCacheTagPurge},
		"the response is not an object":         {workerPurged, reply{200, `[true]`}, ErrCacheTagPurge},
		"the response is null":                  {workerPurged, reply{200, `null`}, ErrCacheTagPurge},
		"the response is empty":                 {workerPurged, reply{200, ``}, ErrCacheTagPurge},
		// Both failed; the Worker purge's failure is the one reported.
		"both edge purges fail": {reply{status: 500}, reply{500, ``}, ErrWorkerPurge},
	}

	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			built := newFixture(t, []reply{test.edge}, []reply{test.zone})

			err := built.purge.Purge(context.Background(), privateSource)

			if !errors.Is(err, test.want) {
				t.Fatalf("err = %v, want %v", err, test.want)
			}
			// The two edge purges are independent, so one failing does not stop the other.
			if len(built.edge.received()) != 1 || len(built.zone.received()) != 1 {
				t.Fatalf("edge %d, zone %d", len(built.edge.received()), len(built.zone.received()))
			}
			if entries := built.logger.recorded(); len(entries) != 1 || entries[0].event.Event != "control.purge.failed" {
				t.Fatalf("logged %+v", entries)
			}
		})
	}
}

func TestPurgeFailsWhenAnEdgeEndpointIsUnreachable(t *testing.T) {
	built := newFixture(t, []reply{workerPurged}, []reply{zonePurged})
	built.edge.server.Close()

	if err := built.purge.Purge(context.Background(), privateSource); !errors.Is(err, ErrWorkerPurge) {
		t.Fatalf("err = %v, want %v", err, ErrWorkerPurge)
	}
	if len(built.zone.received()) != 1 {
		t.Fatal("the zone purge did not run")
	}
}

func TestPurgeRetriesSafelyAfterACloudflareFailure(t *testing.T) {
	built := newFixture(t, []reply{workerPurged}, []reply{{200, `{"success":false}`}, zonePurged})
	identity := jobs.SourceIdentity{SpaceID: "example-private", SourceID: "source"}
	built.ledger.jobs[identity] = 1

	if err := built.purge.Purge(context.Background(), privateSource); !errors.Is(err, ErrCacheTagPurge) {
		t.Fatalf("err = %v, want %v", err, ErrCacheTagPurge)
	}
	if len(built.ledger.jobs) != 0 {
		t.Fatal("the failed purge left the source's jobs")
	}
	if err := built.purge.Purge(context.Background(), privateSource); err != nil {
		t.Fatal(err)
	}
	if len(built.edge.received())+len(built.zone.received()) != 4 {
		t.Fatalf("edge %d, zone %d", len(built.edge.received()), len(built.zone.received()))
	}
}

// cannedClient answers purge requests in memory, so a test can run on a fake clock.
type cannedClient struct{}

func (cannedClient) Do(request *http.Request) (*http.Response, error) {
	answer := workerPurged
	if strings.Contains(request.URL.Path, "/purge_cache") {
		answer = zonePurged
	}

	return &http.Response{
		StatusCode: answer.status,
		Body:       io.NopCloser(strings.NewReader(answer.body)),
		Header:     http.Header{},
	}, nil
}

// gatedStore holds every Master Preview listing until the test releases it.
type gatedStore struct {
	mu       sync.Mutex
	waiting  []chan struct{}
	running  int
	peak     int
	finished int
}

func (fake *gatedStore) List(ctx context.Context, prefix string, _ string) (ObjectPage, error) {
	if !strings.HasPrefix(prefix, "masters/") {
		return ObjectPage{}, nil
	}

	gate := make(chan struct{})
	fake.mu.Lock()
	fake.waiting = append(fake.waiting, gate)
	fake.running++
	fake.peak = max(fake.peak, fake.running)
	fake.mu.Unlock()

	defer func() {
		fake.mu.Lock()
		fake.running--
		fake.finished++
		fake.mu.Unlock()
	}()

	select {
	case <-gate:
		return ObjectPage{}, nil
	case <-ctx.Done():
		return ObjectPage{}, ctx.Err()
	}
}

func (fake *gatedStore) Delete(context.Context, []string) error { return nil }

func (fake *gatedStore) held() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return len(fake.waiting)
}

// releaseOne lets the longest-held listing finish.
func (fake *gatedStore) releaseOne() {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	close(fake.waiting[0])
	fake.waiting = fake.waiting[1:]
}

func newGatedPurge(t *testing.T) (*SourcePurge, *gatedStore, *ledger, *recordingLogger) {
	t.Helper()

	gated, ledger, logger := &gatedStore{}, newLedger(), &recordingLogger{}
	purge, err := New(Config{
		Logger: logger, Lifecycle: ledger, Store: gated, HTTP: cannedClient{},
		CloudflareZoneID: "zone-id", CloudflareAPIToken: zoneToken,
		EdgeBaseURL: "https://edge.shutter.test", EdgeAuthToken: edgeToken,
	})
	if err != nil {
		t.Fatal(err)
	}

	return purge, gated, ledger, logger
}

func publicSource(sourceID string) Source {
	return Source{SpaceID: "example-public", SourceID: sourceID, RouteClass: protocol.RoutePublic}
}

func TestPurgeRunsABoundedNumberAtOnceSoTheyCannotDrainThePool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		purge, gated, ledger, _ := newGatedPurge(t)

		results := make(chan error, 4)
		for _, sourceID := range []string{"one", "two", "three", "four"} {
			go func() { results <- purge.Purge(t.Context(), publicSource(sourceID)) }()
		}
		synctest.Wait()

		if gated.held() != MaxConcurrent {
			t.Fatalf("%d purges reached the media store", gated.held())
		}
		// The queued purges hold no connection while they wait.
		if ledger.holding() != MaxConcurrent {
			t.Fatalf("%d purges hold the ledger", ledger.holding())
		}

		for range 4 {
			synctest.Wait()
			gated.releaseOne()
		}
		for range 4 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}

		if gated.peak != MaxConcurrent || ledger.peakHolders != MaxConcurrent {
			t.Fatalf("peak %d purges, %d ledger holders", gated.peak, ledger.peakHolders)
		}
	})
}

func TestPurgeHandsAFreedSlotToAQueuedPurge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		purge, gated, ledger, logger := newGatedPurge(t)

		running := make(chan error, MaxConcurrent)
		for _, sourceID := range []string{"one", "two"} {
			go func() { running <- purge.Purge(t.Context(), publicSource(sourceID)) }()
		}
		synctest.Wait()

		queued := make(chan error, 1)
		go func() { queued <- purge.Purge(t.Context(), publicSource("three")) }()
		synctest.Wait()
		if gated.held() != MaxConcurrent || ledger.holding() != MaxConcurrent {
			t.Fatalf("held %d, holders %d", gated.held(), ledger.holding())
		}

		gated.releaseOne()
		gated.releaseOne()
		for range MaxConcurrent {
			if err := <-running; err != nil {
				t.Fatal(err)
			}
		}

		// A freed slot went to the queued purge, which now holds a listing.
		synctest.Wait()
		if gated.held() != 1 || ledger.holding() != 1 {
			t.Fatalf("held %d, holders %d", gated.held(), ledger.holding())
		}
		gated.releaseOne()
		if err := <-queued; err != nil {
			t.Fatal(err)
		}
		if entries := logger.recorded(); len(entries) != 3 {
			t.Fatalf("logged %+v", entries)
		}
	})
}

func TestLimiterRefusesARunThatWaitsTooLongAndFreesNothingItNeverHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		holding := make(chan struct{}, MaxConcurrent)
		slots := newLimiter(MaxConcurrent, QueueTimeout)
		done := make(chan error, MaxConcurrent)
		for range MaxConcurrent {
			go func() {
				done <- slots.run(t.Context(), func() error {
					holding <- struct{}{}
					<-gate

					return nil
				})
			}()
		}
		for range MaxConcurrent {
			<-holding
		}

		started := time.Now()
		err := slots.run(t.Context(), func() error {
			t.Error("a run started without a slot")

			return nil
		})
		if !errors.Is(err, ErrQueueWait) {
			t.Fatalf("err = %v, want %v", err, ErrQueueWait)
		}
		if waited := time.Since(started); waited != QueueTimeout {
			t.Fatalf("the queued run waited %v", waited)
		}

		// The refused waiter left the queue, so the slots are simply freed.
		close(gate)
		for range MaxConcurrent {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if slots.active != 0 || len(slots.queue) != 0 {
			t.Fatalf("active %d, queued %d", slots.active, len(slots.queue))
		}
	})
}

func TestPurgeFailsAPurgeThatWaitsTooLongForASlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := &recordingLogger{}
		release := make(chan struct{})
		blocked := &blockingLedger{release: release}
		purge, err := New(Config{
			Logger: logger, Lifecycle: blocked, Store: &store{}, HTTP: cannedClient{},
			EdgeBaseURL: "https://edge.shutter.test",
		})
		if err != nil {
			t.Fatal(err)
		}

		running := make(chan error, MaxConcurrent)
		for _, sourceID := range []string{"one", "two"} {
			go func() { running <- purge.Purge(t.Context(), publicSource(sourceID)) }()
		}
		synctest.Wait()

		err = purge.Purge(t.Context(), publicSource("three"))
		if !errors.Is(err, ErrQueueWait) {
			t.Fatalf("err = %v, want %v", err, ErrQueueWait)
		}
		wantLog := []logEntry{{telemetry.Error, protocol.Event{
			Event:       "control.purge.failed",
			SourceHash:  protocol.SourceFingerprint("example-public", "three"),
			Outcome:     "failed",
			FailureCode: "service_unavailable",
		}}}
		if got := logger.recorded(); !reflect.DeepEqual(got, wantLog) {
			t.Fatalf("logged %+v, want %+v", got, wantLog)
		}
		if blocked.entered() != MaxConcurrent {
			t.Fatalf("%d purges reached the ledger", blocked.entered())
		}

		close(release)
		for range MaxConcurrent {
			if err := <-running; err != nil {
				t.Fatal(err)
			}
		}
	})
}

// blockingLedger holds every purge at the source lock until released.
type blockingLedger struct {
	mu      sync.Mutex
	entries int
	release chan struct{}
}

func (fake *blockingLedger) WithInvalidatedSource(
	ctx context.Context, _ jobs.SourceIdentity, whileExclusive func(ctx context.Context) error,
) (int64, error) {
	fake.mu.Lock()
	fake.entries++
	fake.mu.Unlock()

	<-fake.release

	return 0, whileExclusive(ctx)
}

func (fake *blockingLedger) entered() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return fake.entries
}

func TestPurgeStopsWaitingForASlotWhenItsContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		purge, err := New(Config{
			Logger: &recordingLogger{}, Lifecycle: &blockingLedger{release: release}, Store: &store{},
			HTTP: cannedClient{}, EdgeBaseURL: "https://edge.shutter.test",
		})
		if err != nil {
			t.Fatal(err)
		}

		running := make(chan error, MaxConcurrent)
		for _, sourceID := range []string{"one", "two"} {
			go func() { running <- purge.Purge(t.Context(), publicSource(sourceID)) }()
		}
		synctest.Wait()

		request, abandon := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, abandon)
		if err := purge.Purge(request, publicSource("three")); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want %v", err, context.Canceled)
		}

		close(release)
		for range MaxConcurrent {
			if err := <-running; err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestPurgeFailsAStepThatOverrunsItsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		purge, gated, ledger, logger := newGatedPurge(t)
		started := time.Now()

		err := purge.Purge(t.Context(), publicSource("one"))

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want %v", err, context.DeadlineExceeded)
		}
		if elapsed := time.Since(started); elapsed != StepTimeout {
			t.Fatalf("the purge ended after %v", elapsed)
		}
		if gated.finished != 1 || ledger.holding() != 0 {
			t.Fatalf("finished %d listings, %d ledger holders", gated.finished, ledger.holding())
		}
		if entries := logger.recorded(); len(entries) != 1 || entries[0].event.Event != "control.purge.failed" {
			t.Fatalf("logged %+v", entries)
		}
	})
}

func TestLimiterHandsAFreedSlotToTheLongestWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := newLimiter(1, QueueTimeout)
		order := make(chan string, 3)
		gates := map[string]chan struct{}{"first": make(chan struct{}), "second": make(chan struct{}), "third": make(chan struct{})}

		for _, name := range []string{"first", "second", "third"} {
			go func() {
				_ = slots.run(t.Context(), func() error {
					order <- name
					<-gates[name]

					return nil
				})
			}()
			synctest.Wait()
		}

		for _, name := range []string{"first", "second", "third"} {
			if got := <-order; got != name {
				t.Fatalf("%s ran when %s was next in line", got, name)
			}
			close(gates[name])
		}
		synctest.Wait()
		if slots.active != 0 {
			t.Fatalf("%d slots still taken", slots.active)
		}
	})
}

var _ Lifecycle = jobs.Lifecycle(nil)
