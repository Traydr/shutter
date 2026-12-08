package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"shutter/internal/protocol"
)

// ServiceName is the name every log line and exported record carries.
const ServiceName = "shutter-control"

// DefaultVersion is the service version reported when the build names none.
const DefaultVersion = "0.1.0"

// Options are the logger's dependencies. The zero value logs to stdout and
// reads everything else from the environment.
type Options struct {
	// Stdout receives one JSON line per event; nil means os.Stdout.
	Stdout io.Writer
	// Version is the service version; "" means DefaultVersion.
	Version string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// BatchDelay is how long a record waits for others before it is exported;
	// zero means one second.
	BatchDelay time.Duration
	// AllowedOTLPEndpoints replaces the environment's approved endpoints when
	// it is not nil.
	AllowedOTLPEndpoints []string
	// HTTPClient sends exports; nil means a client that follows no redirect
	// and uses no proxy.
	HTTPClient *http.Client
}

// Log is Control's operational log. It writes each sanitized event to stdout
// and, when an approved OTLP endpoint is configured, exports the same events
// there in batches.
type Log struct {
	mu     sync.Mutex
	stdout io.Writer
	now    func() time.Time
	// exporter is nil when nothing is exported.
	exporter *batchExporter
}

var _ Logger = (*Log)(nil)

// New builds the logger. A configured export destination that may not be used
// is reported once on stdout and disables the export; stdout logging works
// either way.
func New(environment Environment, options Options) *Log {
	log := &Log{stdout: options.Stdout, now: options.Now}
	if log.stdout == nil {
		log.stdout = os.Stdout
	}
	if log.now == nil {
		log.now = time.Now
	}
	if environment.OTLPEndpoint == "" {
		return log
	}

	config, err := ReadOTLPConfig(environment, options.AllowedOTLPEndpoints)
	if err != nil || config == nil {
		log.write(Error, protocol.Event{
			Event:       "control.telemetry.configuration_failed",
			Outcome:     "failed",
			FailureCode: "service_unavailable",
			ErrorType:   "ConfigurationError",
		})

		return log
	}

	version := options.Version
	if version == "" {
		version = DefaultVersion
	}
	delay := options.BatchDelay
	if delay <= 0 {
		delay = defaultBatchDelay
	}
	log.exporter = newBatchExporter(exporterConfig{
		destination: *config,
		resource:    resourceAttributes(environment, version),
		version:     version,
		delay:       delay,
		client:      options.HTTPClient,
		now:         log.now,
		report: func(failures int64) {
			log.write(Error, protocol.Event{
				Event:       "control.telemetry.export_failed",
				Outcome:     "failed",
				FailureCode: "service_unavailable",
				Count:       &failures,
			})
		},
	})

	return log
}

// stdoutLine is one line of the log: the fields Railway and pino readers
// expect, then the event's own. The outer level shadows the event's.
type stdoutLine struct {
	// Level is a label, not a number: Railway reads a line's severity only from a label.
	Level string `json:"level"`
	// Time is the epoch time in milliseconds.
	Time    int64  `json:"time"`
	Service string `json:"service"`
	protocol.Event
}

// write puts one sanitized event on stdout. A line that cannot be written is
// dropped: logging never fails the caller.
func (log *Log) write(level Level, event protocol.Event) protocol.Event {
	sanitized := event.Sanitize()

	var line bytes.Buffer
	encoder := json.NewEncoder(&line)
	// A route such as "<unmatched>" stays readable in the log.
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(stdoutLine{
		Level:   string(label(level)),
		Time:    log.now().UnixMilli(),
		Service: ServiceName,
		Event:   sanitized,
	}); err != nil {
		return sanitized
	}

	log.mu.Lock()
	defer log.mu.Unlock()
	_, _ = log.stdout.Write(line.Bytes())

	return sanitized
}

// label reduces a level to one of the two the log has.
func label(level Level) Level {
	if level == Error {
		return Error
	}

	return Info
}

// Emit logs one event. Only its allowlisted, well-formed fields reach a sink.
// It never blocks on the network: a record that does not fit the export queue
// is dropped from the export and still written to stdout.
func (log *Log) Emit(level Level, event protocol.Event) {
	sanitized := log.write(level, event)
	if log.exporter != nil {
		log.exporter.enqueue(label(level), sanitized, log.now())
	}
}

// Shutdown exports what is queued and stops exporting. It returns when the
// queue is flushed or ctx ends, whichever is first; a later call waits for the
// same flush. Events logged afterwards still reach stdout.
func (log *Log) Shutdown(ctx context.Context) error {
	if log.exporter == nil {
		return nil
	}

	return log.exporter.shutdown(ctx)
}

// resourceAttributes describes the process that produced the records.
func resourceAttributes(environment Environment, version string) []attribute {
	serviceVersion := environment.RailwayGitCommitSHA
	if serviceVersion == "" {
		serviceVersion = version
	}
	deployment := environment.RailwayEnvironmentName
	if deployment == "" {
		deployment = environment.NodeEnv
	}
	if deployment == "" {
		deployment = "development"
	}

	attributes := []attribute{
		stringAttribute("service.name", ServiceName),
		stringAttribute("service.namespace", "shutter"),
		stringAttribute("service.version", serviceVersion),
		stringAttribute("deployment.environment.name", deployment),
	}
	if environment.RailwayReplicaID != "" {
		attributes = append(attributes, stringAttribute("service.instance.id", environment.RailwayReplicaID))
	}
	if environment.RailwayReplicaRegion != "" {
		attributes = append(attributes, stringAttribute("cloud.region", environment.RailwayReplicaRegion))
	}
	if environment.RailwayDeploymentID != "" {
		attributes = append(attributes, stringAttribute("railway.deployment.id", environment.RailwayDeploymentID))
	}

	return attributes
}

// eventAttributes projects a sanitized event onto its OpenTelemetry
// semantic-convention names. Only a field the event carries becomes an attribute.
func eventAttributes(event protocol.Event) []attribute {
	attributes := []attribute{stringAttribute("event.name", event.Event)}

	text := func(key string, value string) {
		if value != "" {
			attributes = append(attributes, stringAttribute(key, value))
		}
	}
	number := func(key string, value *int64) {
		if value != nil {
			attributes = append(attributes, intAttribute(key, *value))
		}
	}

	text("shutter.source.hash", event.SourceHash)
	text("shutter.processing_token.hash", event.ProcessingTokenHash)
	text("shutter.preview.kind", event.Kind)
	number("shutter.execution.cycle", event.ExecutionCycle)
	number("shutter.attempt.number", event.AttemptNumber)
	number("shutter.duration_ms", event.DurationMs)
	text("shutter.outcome", event.Outcome)
	text("shutter.failure.code", event.FailureCode)
	number("shutter.count", event.Count)
	text("request.id", event.RequestID)
	text("http.request.method", event.HTTPMethod)
	text("http.route", event.HTTPRoute)
	if event.HTTPStatusCode != 0 {
		attributes = append(attributes, intAttribute("http.response.status_code", int64(event.HTTPStatusCode)))
	}
	text("error.type", event.ErrorType)
	text("shutter.features", event.Features)

	return attributes
}
