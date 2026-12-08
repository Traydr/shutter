// Package purge is Source Purge: it removes everything Shutter derived from one
// Source Object. Under the source's lock it deletes the source's Preview Jobs,
// its cached Image Optimizations and Master Previews in the media store, and
// the edge cache entries tagged with the source.
package purge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"shutter/internal/jobs"
	"shutter/internal/protocol"
	"shutter/internal/telemetry"
)

const (
	// StepTimeout is how long one step of a purge may take: one media store
	// list or delete request, the Worker cache purge, or the zone purge. A step
	// that overruns fails the purge with a retryable error rather than holding
	// its database connection open.
	StepTimeout = 10 * time.Second
	// MaxConcurrent is how many purges may run at once. Each holds a pooled
	// database connection (with the source's advisory lock) for its whole run,
	// so the limit keeps a burst of purges from starving the optimize path of
	// connections.
	MaxConcurrent = 2
	// QueueTimeout is how long a purge waits for a free slot before it fails
	// with a retryable error.
	QueueTimeout = 10 * time.Second
)

// CloudflareAPI is the origin of the Cloudflare API the zone purge calls.
const CloudflareAPI = "https://api.cloudflare.com"

// edgePurgeRoute is the Edge route that purges Workers Caching by tag.
const edgePurgeRoute = "/internal/v1/cache/purge"

// maxPurgeReplyBytes bounds how much of a Cloudflare purge response is read.
const maxPurgeReplyBytes = 1 << 20

// Every failure of a purge is retryable: the route answers each with the same
// `503`. The values exist so tests and callers can tell the stages apart. An
// error returned by Purge may wrap a cause from the store or the network, so it
// is for errors.Is, never for a log line or a response.
var (
	ErrDeletionFailed  = errors.New("media store deletion failed")
	ErrListingFailed   = errors.New("media store listing pagination failed")
	ErrQueueWait       = errors.New("source purge queue wait exceeded")
	ErrWorkerPurge     = errors.New("worker cache purge failed")
	ErrCacheTagPurge   = errors.New("cache tag purge failed")
	errMissingSettings = errors.New("source purge is not fully configured")
)

// Source is a Source Object to purge, with the route class of its active Space.
type Source struct {
	SpaceID  string
	SourceID string
	// RouteClass says which cache prefix can hold the source's optimized
	// images. The Edge keys them by the Space's route class, which never
	// changes (migration 0000 rejects the update), so the other route class's
	// prefix is always empty.
	RouteClass protocol.RouteClass
}

// ObjectPage is one page of an object listing.
type ObjectPage struct {
	Keys []string
	// Truncated says more keys follow; NextContinuation then names the next page.
	Truncated        bool
	NextContinuation string
}

// ObjectStore is the part of the media store a purge uses, already bound to
// the bucket. Each call is one request and ends when ctx does.
type ObjectStore interface {
	// List returns the page of keys under prefix that continuation names; the
	// first page is "".
	List(ctx context.Context, prefix string, continuation string) (ObjectPage, error)
	// Delete removes the keys. It must return an error when the store refuses
	// any one of them.
	Delete(ctx context.Context, keys []string) error
}

// HTTPClient sends the two edge purge requests. *http.Client satisfies it.
type HTTPClient interface {
	Do(request *http.Request) (*http.Response, error)
}

// Lifecycle is the part of the job ledger a purge uses. jobs.Lifecycle satisfies it.
type Lifecycle interface {
	WithInvalidatedSource(ctx context.Context, source jobs.SourceIdentity, whileExclusive func(ctx context.Context) error) (int64, error)
}

// Config is everything a SourcePurge needs.
type Config struct {
	Logger             telemetry.Logger
	Lifecycle          Lifecycle
	Store              ObjectStore
	CloudflareZoneID   string
	CloudflareAPIToken string
	EdgeBaseURL        string
	EdgeAuthToken      string
	HTTP               HTTPClient
	// CloudflareAPI replaces the Cloudflare API origin when it is not empty.
	CloudflareAPI string
}

// SourcePurge purges sources, a bounded number at a time.
type SourcePurge struct {
	config  Config
	edgeURL string
	zoneURL string
	slots   *limiter
}

// New builds a SourcePurge. It fails when the Edge base URL cannot be read.
func New(config Config) (*SourcePurge, error) {
	if config.Logger == nil || config.Lifecycle == nil || config.Store == nil || config.HTTP == nil {
		return nil, errMissingSettings
	}

	edge, err := url.Parse(config.EdgeBaseURL)
	if err != nil || edge.Host == "" || edge.Scheme != "http" && edge.Scheme != "https" {
		return nil, errors.New("the Edge base URL is not an HTTP URL")
	}

	api := config.CloudflareAPI
	if api == "" {
		api = CloudflareAPI
	}

	return &SourcePurge{
		config:  config,
		edgeURL: edge.ResolveReference(&url.URL{Path: edgePurgeRoute}).String(),
		zoneURL: api + "/client/v4/zones/" + protocol.EncodeURIComponent(config.CloudflareZoneID) + "/purge_cache",
		slots:   newLimiter(MaxConcurrent, QueueTimeout),
	}, nil
}

// deletePrefix deletes every object under prefix, one page at a time.
func deletePrefix(ctx context.Context, store ObjectStore, prefix string) error {
	continuation := ""
	for {
		page, err := listPage(ctx, store, prefix, continuation)
		if err != nil {
			return err
		}

		if len(page.Keys) > 0 {
			if err := deleteKeys(ctx, store, page.Keys); err != nil {
				return err
			}
		}

		if !page.Truncated {
			return nil
		}
		if page.NextContinuation == "" {
			return ErrListingFailed
		}
		continuation = page.NextContinuation
	}
}

func listPage(ctx context.Context, store ObjectStore, prefix string, continuation string) (ObjectPage, error) {
	step, cancel := context.WithTimeout(ctx, StepTimeout)
	defer cancel()

	return store.List(step, prefix, continuation)
}

func deleteKeys(ctx context.Context, store ObjectStore, keys []string) error {
	step, cancel := context.WithTimeout(ctx, StepTimeout)
	defer cancel()

	if err := store.Delete(step, keys); err != nil {
		return fmt.Errorf("%w: %w", ErrDeletionFailed, err)
	}

	return nil
}

type tagsBody struct {
	Tags []string `json:"tags"`
}

// postTags sends one authenticated tag purge and returns its response.
func (purge *SourcePurge) postTags(ctx context.Context, address string, token string, tag string) (*http.Response, error) {
	body, err := json.Marshal(tagsBody{Tags: []string{tag}})
	if err != nil {
		return nil, err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")

	return purge.config.HTTP.Do(request)
}

func succeeded(response *http.Response) bool {
	return response.StatusCode >= 200 && response.StatusCode <= 299
}

// purgeEdgeCache clears the source's tag from Workers Caching through the Edge.
func (purge *SourcePurge) purgeEdgeCache(ctx context.Context, tag string) error {
	step, cancel := context.WithTimeout(ctx, StepTimeout)
	defer cancel()

	response, err := purge.postTags(step, purge.edgeURL, purge.config.EdgeAuthToken, tag)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrWorkerPurge, err)
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxPurgeReplyBytes))

	if !succeeded(response) {
		return ErrWorkerPurge
	}

	return nil
}

// purgeZoneTag clears the source's tag from the zone's cache through the
// Cloudflare API, whose response says in `success` whether it did.
func (purge *SourcePurge) purgeZoneTag(ctx context.Context, tag string) error {
	step, cancel := context.WithTimeout(ctx, StepTimeout)
	defer cancel()

	response, err := purge.postTags(step, purge.zoneURL, purge.config.CloudflareAPIToken, tag)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCacheTagPurge, err)
	}
	defer func() { _ = response.Body.Close() }()

	if !succeeded(response) {
		return ErrCacheTagPurge
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxPurgeReplyBytes+1))
	if err != nil || len(body) > maxPurgeReplyBytes {
		return ErrCacheTagPurge
	}

	// The one field of the response that decides success.
	var result map[string]json.RawMessage
	if json.Unmarshal(body, &result) != nil || string(result["success"]) != "true" {
		return ErrCacheTagPurge
	}

	return nil
}

// both runs two steps side by side, waits for both, and returns the first
// one's error before the second's.
func both(first func() error, second func() error) error {
	secondDone := make(chan error, 1)
	go func() { secondDone <- second() }()

	firstErr := first()
	secondErr := <-secondDone
	if firstErr != nil {
		return firstErr
	}

	return secondErr
}

func (purge *SourcePurge) purgeExclusively(ctx context.Context, source Source) error {
	// The two prefixes hold different objects, so they are deleted side by
	// side; both finish before the edge purges start, so a concurrent edge
	// request cannot refill a purged cache from the media store.
	cachePrefix := protocol.R2CachePurgePrefix(source.RouteClass, source.SpaceID, source.SourceID)
	masterPrefix := protocol.MasterPurgePrefix(source.SpaceID, source.SourceID)
	err := both(
		func() error { return deletePrefix(ctx, purge.config.Store, cachePrefix) },
		func() error { return deletePrefix(ctx, purge.config.Store, masterPrefix) },
	)
	if err != nil {
		return err
	}

	// The two edge purges clear separate stores: the Edge route clears Workers
	// Caching, which the Edge does not enable, and the zone purge clears the
	// Cache API entries (ADR 0031). Neither refills the other, so they run side
	// by side, and both are waited on so no request outlives the purge. If
	// Workers Caching is enabled in front of the Worker, the zone purge must
	// finish first instead.
	tag := protocol.SourceCacheTag(source.SpaceID, source.SourceID)

	return both(
		func() error { return purge.purgeEdgeCache(ctx, tag) },
		func() error { return purge.purgeZoneTag(ctx, tag) },
	)
}

func (purge *SourcePurge) event(name string, source Source) protocol.Event {
	return protocol.Event{Event: name, SourceHash: protocol.SourceFingerprint(source.SpaceID, source.SourceID)}
}

// Purge removes everything derived from the source. It waits for a free slot,
// at most QueueTimeout, and for ctx. Any error means the purge may be
// incomplete and is safe to run again.
func (purge *SourcePurge) Purge(ctx context.Context, source Source) error {
	err := purge.slots.run(ctx, func() error {
		_, err := purge.config.Lifecycle.WithInvalidatedSource(
			ctx,
			jobs.SourceIdentity{SpaceID: source.SpaceID, SourceID: source.SourceID},
			func(exclusive context.Context) error { return purge.purgeExclusively(exclusive, source) },
		)

		return err
	})
	if err != nil {
		failed := purge.event("control.purge.failed", source)
		failed.Outcome = "failed"
		failed.FailureCode = "service_unavailable"
		purge.config.Logger.Emit(telemetry.Error, failed)

		return err
	}

	completed := purge.event("control.purge.completed", source)
	completed.Outcome = "ready"
	purge.config.Logger.Emit(telemetry.Info, completed)

	return nil
}
