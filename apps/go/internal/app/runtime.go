package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"shutter/internal/addressguard"
	"shutter/internal/clock"
	"shutter/internal/control"
	"shutter/internal/control/adminapi"
	"shutter/internal/control/jobapi"
	"shutter/internal/control/optimize"
	"shutter/internal/database"
	"shutter/internal/dispatch"
	"shutter/internal/imgproxy"
	"shutter/internal/jobs"
	"shutter/internal/objectstore"
	"shutter/internal/protocol"
	"shutter/internal/purge"
	"shutter/internal/recovery"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
	"shutter/internal/telemetry"
)

// ExecutorWakeTimeout is how long one wake attempt waits for its invocation:
// the Executor's ten-minute attempt deadline, plus a minute for the claim, the
// report, and cleanup.
const ExecutorWakeTimeout = 11 * time.Minute

// ConfigError is a variable that is set but cannot be used. A supplied but
// malformed value fails the boot instead of building a component that answers
// 503 to every request; an absent value only disables the feature, and appears
// in the boot report. The error names the variable and the rule, never the value.
type ConfigError struct {
	Variable string
	Reason   string
}

func (err *ConfigError) Error() string {
	return err.Variable + " is set but not usable: " + err.Reason
}

// Dependencies is everything Build does not derive from the environment. Only
// Logger is required; every other field has the production default its comment names.
type Dependencies struct {
	Logger telemetry.Logger
	// Now is the clock; clock.System when nil.
	Now clock.Clock
	// Random supplies tokens, Capability Keys, and nonces; crypto/rand when nil.
	Random io.Reader
	// Pool is used instead of opening DATABASE_URL. The runtime does not close it.
	Pool *pgxpool.Pool
	// ProcessingTokens replaces the claim-token generator when it is not nil.
	ProcessingTokens func() string
	// WakeRequest sends Executor wakes; dispatch.NewHTTPWakeRequest when nil.
	WakeRequest dispatch.WakeRequest
	// ImgproxyFetch reaches imgproxy; a dedicated keep-alive pool when nil.
	ImgproxyFetch optimize.Fetch
	// HTTP sends a Source Purge's requests to the Edge and to the Cloudflare
	// API; directClient(), which uses no proxy, when nil.
	HTTP purge.HTTPClient
	// CloudflareAPI replaces the Cloudflare API origin when it is not empty.
	CloudflareAPI string
	// StoreHTTP reaches the Media Store; directClient(), which uses no proxy,
	// when nil.
	StoreHTTP *http.Client
	// Presign signs s3 resolver reads; resolvers.PresignS3 when nil.
	Presign resolvers.Presign
	// ProbeLocation and AddressLookup are the admin resolver test's network
	// access; nil means a pinned HTTPS request and DNS.
	ProbeLocation addressguard.ProbeLocation
	AddressLookup addressguard.Lookup
}

// Runtime is Control resolved from an environment: which features are on and
// what each route family runs against.
type Runtime struct {
	Features Features
	Logger   telemetry.Logger
	Now      clock.Clock
	// Registry is nil when the Space Registry is not configured.
	Registry registry.Registry
	// Jobs is nil when the Job API is not configured; its routes then answer 503.
	Jobs     *jobapi.Runtime
	Admin    adminapi.Runtime
	Optimize optimize.Runtime
	// EdgeRefresh records the registry generation the Edge last said it serves.
	EdgeRefresh *control.EdgeRefreshTracker

	edgeConfigToken string

	pool        *pgxpool.Pool
	ownsPool    bool
	postgres    *registry.Postgres
	drains      *dispatch.Drains
	jobDispatch *recovery.JobDispatch
	imgproxy    *imgproxy.Transport
	closing     sync.Once
}

// usableDatabaseURL refuses a DATABASE_URL that does not name Postgres.
func usableDatabaseURL(env control.Env) error {
	if env.DatabaseURL == "" {
		return nil
	}

	lowered := strings.ToLower(env.DatabaseURL)
	if !strings.HasPrefix(lowered, "postgres:") && !strings.HasPrefix(lowered, "postgresql:") {
		return &ConfigError{Variable: "DATABASE_URL", Reason: "expected a postgres:// or postgresql:// URL"}
	}

	return nil
}

func configuredEncryption(env control.Env) ([]byte, error) {
	if env.ShutterEncryptionKey == "" {
		return nil, nil
	}

	key, err := registry.DecodeEncryptionKey(env.ShutterEncryptionKey)
	if err != nil {
		return nil, &ConfigError{Variable: "SHUTTER_ENCRYPTION_KEY", Reason: "expected 32 bytes encoded as hex or base64url"}
	}

	return key, nil
}

// configuredImgproxy decodes the imgproxy variables once.
func configuredImgproxy(env control.Env) (*imgproxy.Endpoint, error) {
	endpoint, err := imgproxy.ParseConfig(imgproxy.Config{
		BaseURL: env.ImgproxyBaseURL,
		Key:     env.ImgproxyKey,
		Salt:    env.ImgproxySalt,
		Secret:  env.ImgproxySecret,
	})
	if err != nil {
		var refused *imgproxy.ConfigurationError
		if errors.As(err, &refused) {
			return nil, &ConfigError{Variable: refused.Variable, Reason: refused.Message}
		}

		return nil, err
	}

	return &endpoint, nil
}

// configuredStoreEndpoint reads S3_ENDPOINT, nil when it is unset.
func configuredStoreEndpoint(env control.Env) (*url.URL, error) {
	if env.S3Endpoint == "" {
		return nil, nil
	}

	endpoint, err := url.Parse(env.S3Endpoint)
	if err != nil || endpoint.Host == "" || endpoint.User != nil ||
		!strings.EqualFold(endpoint.Scheme, "https") && !strings.EqualFold(endpoint.Scheme, "http") {
		return nil, &ConfigError{Variable: "S3_ENDPOINT", Reason: "expected an http:// or https:// URL without credentials"}
	}

	return endpoint, nil
}

func executorEndpoints(env control.Env) map[protocol.PreviewKind]dispatch.Endpoint {
	endpoints := map[protocol.PreviewKind]dispatch.Endpoint{}
	if env.VideoExecutorBaseURL != "" && env.VideoExecutorToken != "" {
		endpoints[protocol.KindVideo] = dispatch.Endpoint{BaseURL: env.VideoExecutorBaseURL, Token: env.VideoExecutorToken}
	}
	if env.PDFExecutorBaseURL != "" && env.PDFExecutorToken != "" {
		endpoints[protocol.KindPDF] = dispatch.Endpoint{BaseURL: env.PDFExecutorBaseURL, Token: env.PDFExecutorToken}
	}

	return endpoints
}

func constant(value string) func() string {
	return func() string { return value }
}

// Build resolves the environment into a runtime. It opens no connection: the
// pool, the Media Store client, and the imgproxy pool connect on first use.
// The error is a *ConfigError for a value that is set but malformed.
func Build(env control.Env, deps Dependencies) (*Runtime, error) {
	logger := deps.Logger
	if logger == nil {
		return nil, errors.New("app: Dependencies.Logger is required")
	}
	now := deps.Now
	if now == nil {
		now = clock.System
	}

	// Malformed values are rejected here even when the feature they belong to
	// stays disabled for another missing input: a bad value is a bad value.
	encryptionKey, err := configuredEncryption(env)
	if err != nil {
		return nil, err
	}
	if err := usableDatabaseURL(env); err != nil {
		return nil, err
	}
	storeEndpoint, err := configuredStoreEndpoint(env)
	if err != nil {
		return nil, err
	}

	features := readFeatures(env)
	runtime := &Runtime{
		Features:        features,
		Logger:          logger,
		Now:             now,
		EdgeRefresh:     control.NewEdgeRefreshTracker(now),
		edgeConfigToken: env.EdgeConfigToken,
	}
	built := false
	defer func() {
		if !built {
			_ = runtime.Close()
		}
	}()

	// The registry, the job ledger, and the Job API stand or fall together:
	// Space authorization opens Capability Keys, so a registry without
	// encryption could only ever answer 503 on the routes that need it.
	var lifecycle *jobs.Postgres
	if features.Ready(FeatureSpaceRegistry) {
		runtime.pool = deps.Pool
		if runtime.pool == nil {
			pool, err := database.Open(context.Background(), env.DatabaseURL)
			if err != nil {
				return nil, &ConfigError{Variable: "DATABASE_URL", Reason: "not a valid Postgres connection string"}
			}
			runtime.pool, runtime.ownsPool = pool, true
		}

		ledgerOptions := []jobs.Option{}
		if deps.ProcessingTokens != nil {
			ledgerOptions = append(ledgerOptions, jobs.WithProcessingTokens(deps.ProcessingTokens))
		}
		lifecycle = jobs.NewPostgres(runtime.pool, ledgerOptions...)

		postgres, err := registry.NewPostgres(runtime.pool, registry.Options{
			EncryptionKey: encryptionKey,
			Clock:         now,
			Random:        deps.Random,
			OnUndecryptableKeys: func(_ registry.KeyReadScope, count int) {
				excluded := int64(count)
				logger.Emit(telemetry.Error, protocol.Event{Event: "control.registry.keys_excluded", Count: &excluded})
			},
		})
		if err != nil {
			return nil, &ConfigError{Variable: "SHUTTER_ENCRYPTION_KEY", Reason: "expected 32 bytes encoded as hex or base64url"}
		}
		runtime.postgres = postgres
		runtime.Registry = postgres
	}

	var store *objectstore.Client
	mediaStoreSource := ""
	if features.Ready(FeatureMasterStore) {
		store = &objectstore.Client{
			Endpoint:        storeEndpoint,
			Region:          env.S3Region,
			Bucket:          env.S3Bucket,
			AccessKeyID:     env.S3AccessKeyID,
			SecretAccessKey: env.S3SecretAccessKey,
			HTTP:            deps.StoreHTTP,
			Now:             now,
		}
		if store.HTTP == nil {
			store.HTTP = directClient()
		}
		mediaStoreSource = objectstore.SourcePrefix(storeEndpoint, env.S3Bucket)
	}

	var sourcePurge *purge.SourcePurge
	if store != nil && lifecycle != nil && features.Ready(FeatureSourcePurge) {
		client := deps.HTTP
		if client == nil {
			client = directClient()
		}

		sourcePurge, err = purge.New(purge.Config{
			Logger:             logger,
			Lifecycle:          lifecycle,
			Store:              mediaStore{client: store},
			CloudflareZoneID:   env.CloudflareZoneID,
			CloudflareAPIToken: env.CloudflareCachePurgeToken,
			EdgeBaseURL:        env.EdgeBaseURL,
			EdgeAuthToken:      env.OriginAuthToken,
			HTTP:               client,
			CloudflareAPI:      deps.CloudflareAPI,
		})
		if err != nil {
			return nil, &ConfigError{Variable: "EDGE_BASE_URL", Reason: "expected an http:// or https:// URL"}
		}
	}

	var imgproxyEndpoint *imgproxy.Endpoint
	imgproxyFetch := deps.ImgproxyFetch
	if features.Ready(FeatureImgproxy) {
		imgproxyEndpoint, err = configuredImgproxy(env)
		if err != nil {
			return nil, err
		}
		if imgproxyFetch == nil {
			runtime.imgproxy = imgproxy.NewTransport(0)
			imgproxyFetch = runtime.imgproxy.Fetch
		}
	}

	// Wake endpoints resolve once here. A kind whose Executor is not configured
	// still fails at dispatch time, so a submission is accepted durably and the
	// failure is logged, rather than the whole Job API disappearing. The claim
	// token stands alone: an Executor that polls Control authenticates with its
	// token whether or not Control can wake it.
	wakeRequest := deps.WakeRequest
	if wakeRequest == nil {
		wakeRequest = dispatch.NewHTTPWakeRequest()
	}
	runtime.drains = dispatch.NewDrains(dispatch.DrainsOptions{
		Logger: logger,
		Wake:   dispatch.NewExecutorWake(executorEndpoints(env), wakeRequest, ExecutorWakeTimeout),
	})

	var sourceResolvers resolvers.Service
	var masterStore resolvers.MasterStore
	if store != nil {
		masterStore = resolvers.NewMasterStore(store)
	}

	if runtime.postgres != nil {
		presign := deps.Presign
		if presign == nil {
			presign = resolvers.PresignS3
		}
		sourceResolvers = resolvers.New(runtime.postgres, presign)

		drains := runtime.drains
		runtime.jobDispatch = recovery.NewJobDispatch(recovery.Runtime{
			Logger:    logger,
			Lifecycle: lifecycle,
			Now:       now,
			Drain:     func(kind protocol.PreviewKind) <-chan struct{} { return drains.Drain(kind).Done() },
		})

		executorTokens := map[protocol.PreviewKind]string{
			protocol.KindVideo: env.VideoExecutorToken,
			protocol.KindPDF:   env.PDFExecutorToken,
		}
		runtime.Jobs = &jobapi.Runtime{
			Logger:        logger,
			Lifecycle:     lifecycle,
			Now:           now,
			Registry:      runtime.postgres,
			ExecutorToken: func(kind protocol.PreviewKind) string { return executorTokens[kind] },
			Dispatch:      runtime.jobDispatch,
			Resolvers:     sourceResolvers,
		}
		// A nil *purge.SourcePurge stored in the interface would not compare
		// equal to nil, and the route would call into it.
		if sourcePurge != nil {
			runtime.Jobs.Purge = sourcePurge
		}
	}

	runtime.Admin = adminapi.Runtime{
		Token:                  constant(env.AdminAPIToken),
		Registry:               runtime.Registry,
		Now:                    now,
		ImgproxyAllowedSources: constant(env.ImgproxyAllowedSources),
		MediaStoreSource:       constant(mediaStoreSource),
		EdgeRefresh:            runtime.EdgeRefresh,
		EdgeBaseURL:            constant(env.EdgeBaseURL),
		Resolvers:              sourceResolvers,
		ProbeLocation:          deps.ProbeLocation,
		AddressLookup:          deps.AddressLookup,
	}
	runtime.Optimize = optimize.Runtime{
		Logger:          logger,
		Now:             now,
		OriginAuthToken: constant(env.OriginAuthToken),
		Imgproxy:        imgproxyEndpoint,
		ImgproxyFetch:   imgproxyFetch,
		MasterStore:     masterStore,
		Registry:        runtime.Registry,
		Resolvers:       sourceResolvers,
	}

	built = true

	return runtime, nil
}

// StartRecovery starts the recovery sweep and the retry timers, and returns
// their stop, which also aborts wakes in flight. A runtime without the Job API
// has none to start.
func (runtime *Runtime) StartRecovery() (stop func()) {
	if runtime.jobDispatch == nil {
		return func() {}
	}

	runtime.jobDispatch.Start()

	return func() {
		runtime.jobDispatch.Stop()
		runtime.drains.Close()
	}
}

// Close stops background work, waits for the writes it left in flight, and
// releases the connections the runtime opened. It is safe on a runtime that
// never connected, and safe to call twice.
func (runtime *Runtime) Close() error {
	runtime.closing.Do(func() {
		if runtime.jobDispatch != nil {
			runtime.jobDispatch.Stop()
		}
		if runtime.drains != nil {
			runtime.drains.Close()
			runtime.drains.Wait()
		}
		// API token usage is recorded off the response path; those writes land
		// before the pool goes away.
		if runtime.postgres != nil {
			runtime.postgres.Wait()
		}
		if runtime.imgproxy != nil {
			runtime.imgproxy.Close()
		}
		if runtime.pool != nil && runtime.ownsPool {
			runtime.pool.Close()
		}
	})

	return nil
}

// directClient is the HTTP client for the Media Store, the Cloudflare API, and
// the Edge. It is net/http's default with one change: it takes no proxy from
// the process environment. Control reads configuration only through env.go,
// and the Node service's clients read no proxy variable either.
func directClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil

	return &http.Client{Transport: transport}
}
