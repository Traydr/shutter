package executor

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"shutter/executor/internal/objectstore"
	"shutter/executor/internal/pagecache"
	"shutter/executor/internal/protocol"
)

// Runner is one Executor Invocation.
type Runner func(config *Config) (protocol.InvocationResult, error)

// invocation is one run of the Runner that later wakes can wait on.
type invocation struct {
	done   chan struct{}
	result protocol.InvocationResult
	err    error
}

// Executor is the Executor process: invocations run one at a time (ADR 0004),
// whether a wake or the boot invocation started them. A wake that arrives
// during another invocation waits for it. If that invocation processed a job,
// the wake answers `processed` at once and Control wakes again; if it found
// nothing or failed, the wake runs an invocation of its own, since its job may
// have been submitted after that claim.
type Executor struct {
	kind   protocol.PreviewKind
	config *Config
	run    Runner
	// Settled runs once the Executor has been quiet for SettleDelay after an
	// invocation that did work; nil does nothing.
	Settled func()

	mu       sync.Mutex
	inFlight *invocation
	// worked records an invocation that may have run media tools since the last Settled.
	worked bool
	settle *time.Timer
}

// SettleDelay is how long an Executor waits after its last invocation before it
// gives memory back. Control drains a queue wake by wake, so releasing between
// two jobs of one drain would only make the next job read its tools from disk
// again. It is a variable only so tests can shorten it.
var SettleDelay = 15 * time.Second

// New builds an Executor. Without a config it is unconfigured: it serves its
// health check, refuses every wake, and never claims.
func New(kind protocol.PreviewKind, config *Config, run Runner) *Executor {
	return &Executor{kind: kind, config: config, run: run}
}

func (executor *Executor) invoke() (protocol.InvocationResult, error) {
	for {
		executor.mu.Lock()
		current := executor.inFlight
		if current == nil {
			break
		}
		executor.mu.Unlock()

		<-current.done
		if current.err == nil && current.result == protocol.ResultProcessed {
			return protocol.ResultProcessed, nil
		}
	}

	started := &invocation{done: make(chan struct{})}
	executor.inFlight = started
	if executor.settle != nil {
		executor.settle.Stop()
	}
	executor.mu.Unlock()

	func() {
		defer func() {
			if recover() != nil {
				started.err = errors.New("invocation panicked")
			}
		}()
		started.result, started.err = executor.run(executor.config)
	}()

	executor.mu.Lock()
	executor.inFlight = nil
	if started.err != nil || started.result == protocol.ResultProcessed {
		executor.worked = true
	}
	if executor.worked && executor.Settled != nil {
		executor.settle = time.AfterFunc(SettleDelay, executor.settled)
	}
	executor.mu.Unlock()
	close(started.done)

	return started.result, started.err
}

func (executor *Executor) settled() {
	executor.mu.Lock()
	if executor.inFlight != nil || !executor.worked {
		executor.mu.Unlock()

		return
	}
	executor.worked = false
	executor.mu.Unlock()
	executor.Settled()
}

func (executor *Executor) emitInvocationFailure() {
	executor.events().Error(protocol.Event{
		Event:       "executor.failed",
		Kind:        string(executor.kind),
		Outcome:     "failed",
		FailureCode: "service_unavailable",
	})
}

func (executor *Executor) events() *EventLog {
	if executor.config != nil && executor.config.Events != nil {
		return executor.config.Events
	}

	return StandardEventLog()
}

func credentialDigest(value string) []byte {
	digest := sha256.Sum256([]byte(value))

	return digest[:]
}

func authorizedWake(header string, expectedToken string) bool {
	token, bearer := strings.CutPrefix(header, "Bearer ")
	if len(expectedToken) < 32 || !bearer {
		return false
	}

	return subtle.ConstantTimeCompare(credentialDigest(token), credentialDigest(expectedToken)) == 1
}

func writeJSON(response http.ResponseWriter, status int, body string) {
	response.Header().Set("Content-Type", "application/json")
	response.WriteHeader(status)
	_, _ = io.WriteString(response, body)
}

// ServeHTTP answers the health check and the authenticated
// `POST /internal/v1/run-once` wake.
func (executor *Executor) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	switch {
	case request.Method == http.MethodGet && request.URL.Path == "/healthz":
		writeJSON(response, http.StatusOK, `{"ok":true,"service":"executor-`+string(executor.kind)+`"}`)
	case request.Method == http.MethodPost && request.URL.Path == protocol.WakeRoute:
		executor.wake(response, request)
	default:
		http.NotFound(response, request)
	}
}

func (executor *Executor) wake(response http.ResponseWriter, request *http.Request) {
	if executor.config == nil || executor.run == nil ||
		!authorizedWake(request.Header.Get("Authorization"), executor.config.RoleToken) {
		writeJSON(response, http.StatusUnauthorized, `{"error":{"code":"unauthorized"}}`)

		return
	}

	result, err := executor.invoke()
	if err != nil {
		executor.emitInvocationFailure()
		writeJSON(response, http.StatusServiceUnavailable, `{"error":{"code":"service_unavailable"}}`)

		return
	}

	writeJSON(response, http.StatusOK, `{"result":"`+string(result)+`"}`)
}

// Boot runs one invocation as the process starts, so the wake that started a
// sleeping Executor still gets a job done even if that request was refused while
// the container booted. It returns once the invocation settles, and does
// nothing without configuration.
func (executor *Executor) Boot() {
	if executor.config == nil || executor.run == nil {
		return
	}
	if _, err := executor.invoke(); err != nil {
		executor.emitInvocationFailure()
	}
}

// wait blocks until no invocation is in flight.
func (executor *Executor) wait() {
	for {
		executor.mu.Lock()
		current := executor.inFlight
		executor.mu.Unlock()
		if current == nil {
			return
		}
		<-current.done
	}
}

// ConfigFromEnv reads the Executor's configuration, or returns nil when any
// required variable is missing: the Executor then starts unconfigured and fails closed.
func ConfigFromEnv() *Config {
	controlBaseURL := os.Getenv("CONTROL_BASE_URL")
	roleToken := os.Getenv("EXECUTOR_ROLE_TOKEN")
	endpoint := os.Getenv("S3_ENDPOINT")
	accessKeyID := os.Getenv("S3_ACCESS_KEY_ID")
	secretAccessKey := os.Getenv("S3_SECRET_ACCESS_KEY")
	bucket := os.Getenv("S3_BUCKET")
	for _, value := range []string{controlBaseURL, roleToken, endpoint, accessKeyID, secretAccessKey, bucket} {
		if value == "" {
			return nil
		}
	}

	storeURL, err := url.Parse(endpoint)
	if err != nil || storeURL.Host == "" {
		return nil
	}

	region := os.Getenv("S3_REGION")
	if region == "" {
		region = "auto"
	}

	// No proxy from the environment: every destination is one the protocol names.
	transport := func() *http.Transport {
		return &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          8,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		}
	}

	return &Config{
		ControlBaseURL: controlBaseURL,
		RoleToken:      roleToken,
		Store: &objectstore.Client{
			Endpoint:        storeURL,
			Region:          region,
			Bucket:          bucket,
			AccessKeyID:     accessKeyID,
			SecretAccessKey: secretAccessKey,
			HTTP:            &http.Client{Transport: transport()},
		},
		// A wake can hold its Control connection idle for a whole attempt, so each
		// destination keeps its own small pool.
		Control: &http.Client{Transport: transport()},
		Sources: &http.Client{Transport: transport()},
		Events:  StandardEventLog(),
	}
}

var portPattern = regexp.MustCompile(`^[1-9]\d*$`)

func listenPort() (int, error) {
	value := os.Getenv("PORT")
	if value == "" {
		value = "3000"
	}
	if !portPattern.MatchString(value) {
		return 0, errors.New("PORT must be a positive integer")
	}

	port, err := strconv.Atoi(value)
	if err != nil || port > 65535 {
		return 0, errors.New("PORT is out of range")
	}

	return port, nil
}

// pageCacheRoots are the trees the media tools load from: their executables and
// shared libraries, fonts, and the fontconfig cache.
var pageCacheRoots = []string{"/usr", "/etc", "/var/cache"}

// releaseMemory gives back what a finished job left behind: the page cache of
// the media tools, and the heap the job grew.
func releaseMemory() {
	pagecache.Release(pageCacheRoots)
	debug.FreeOSMemory()
}

// Main serves the Executor for one Processor until it is told to stop, and
// returns the process exit code.
func Main(processor Processor) int {
	// net/http reports some protocol errors through the standard logger, quoting
	// bytes a peer sent. Events are the only thing this process logs.
	log.SetOutput(io.Discard)

	port, err := listenPort()
	if err != nil {
		_, _ = io.WriteString(os.Stderr, err.Error()+"\n")

		return 1
	}

	executor := New(processor.Kind(), ConfigFromEnv(), func(config *Config) (protocol.InvocationResult, error) {
		return RunOnce(config, processor)
	})
	executor.Settled = releaseMemory

	server := &http.Server{
		Addr:              ":" + strconv.Itoa(port),
		Handler:           executor,
		ReadHeaderTimeout: 10 * time.Second,
		// The server's own errors would carry request details; nothing here is worth logging.
		ErrorLog: log.New(io.Discard, "", 0),
	}

	stop, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	served := make(chan error, 1)
	go func() { served <- server.ListenAndServe() }()
	go executor.Boot()

	select {
	case err := <-served:
		if !errors.Is(err, http.ErrServerClosed) {
			executor.emitInvocationFailure()

			return 1
		}
	case <-stop.Done():
	}

	// Stops accepting and lets a wake in flight answer; a boot invocation still
	// running is left to finish too, as it would have under any wake.
	exit := 0
	if err := server.Shutdown(context.Background()); err != nil {
		executor.emitInvocationFailure()
		exit = 1
	}
	executor.wait()

	return exit
}
