package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"shutter/internal/protocol"
)

// The export batching, as the OpenTelemetry SDK's batch processor does it: a
// record waits up to the batch delay for company, a full batch goes at once,
// and a record that arrives while the queue is full is dropped.
const (
	maxExportBatchSize = 512
	maxQueueSize       = 2048
	defaultBatchDelay  = time.Second
	// failureReportInterval is the least time between two export-failure lines,
	// so a destination that is down costs one line a minute, not one per batch.
	failureReportInterval = time.Minute
)

// The severities OTLP assigns the two levels.
const (
	severityInfo  = 9
	severityError = 17
)

// retryBackoff is the pause before an export is resent; each further retry
// waits half as long again. It is a variable only so tests can shorten it.
var retryBackoff = time.Second

// attribute is one OTLP key and value.
type attribute struct {
	Key   string         `json:"key"`
	Value attributeValue `json:"value"`
}

// attributeValue is an OTLP AnyValue holding a string or an integer.
type attributeValue struct {
	StringValue *string `json:"stringValue,omitempty"`
	IntValue    *int64  `json:"intValue,omitempty"`
}

func stringAttribute(key string, value string) attribute {
	return attribute{Key: key, Value: attributeValue{StringValue: &value}}
}

func intAttribute(key string, value int64) attribute {
	return attribute{Key: key, Value: attributeValue{IntValue: &value}}
}

// logRecord is one OTLP log record in its JSON encoding.
type logRecord struct {
	// The timestamps are nanoseconds since the epoch, written as decimal strings.
	TimeUnixNano         string         `json:"timeUnixNano"`
	ObservedTimeUnixNano string         `json:"observedTimeUnixNano"`
	SeverityNumber       int            `json:"severityNumber"`
	SeverityText         string         `json:"severityText"`
	Body                 attributeValue `json:"body"`
	EventName            string         `json:"eventName"`
	Attributes           []attribute    `json:"attributes"`
}

type exportRequest struct {
	ResourceLogs []resourceLogs `json:"resourceLogs"`
}

type resourceLogs struct {
	Resource  resource    `json:"resource"`
	ScopeLogs []scopeLogs `json:"scopeLogs"`
}

type resource struct {
	Attributes []attribute `json:"attributes"`
}

type scopeLogs struct {
	Scope      scope       `json:"scope"`
	LogRecords []logRecord `json:"logRecords"`
}

type scope struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func newLogRecord(level Level, event protocol.Event, at time.Time) logRecord {
	nanos := strconv.FormatInt(at.UnixNano(), 10)
	record := logRecord{
		TimeUnixNano:         nanos,
		ObservedTimeUnixNano: nanos,
		SeverityNumber:       severityInfo,
		SeverityText:         "INFO",
		Body:                 attributeValue{StringValue: &event.Event},
		EventName:            event.Event,
		Attributes:           eventAttributes(event),
	}
	if level == Error {
		record.SeverityNumber = severityError
		record.SeverityText = "ERROR"
	}

	return record
}

type exporterConfig struct {
	destination OTLPConfig
	resource    []attribute
	version     string
	delay       time.Duration
	client      *http.Client
	now         func() time.Time
	// report writes the export-failure line with the failures since the last one.
	report func(failures int64)
}

// batchExporter queues records and posts them to the destination in batches
// from one goroutine, so logging an event never waits on the network.
type batchExporter struct {
	config exporterConfig

	mu     sync.Mutex
	queue  []logRecord
	closed bool

	// wake tells the worker the queue went from empty to not, full that a whole
	// batch is waiting. Both hold at most one pending signal.
	wake chan struct{}
	full chan struct{}
	stop chan struct{}
	done chan struct{}

	stopOnce sync.Once
	// exports is cancelled when a shutdown runs out of time, so no request outlives it.
	exports       context.Context
	cancelExports context.CancelFunc

	lastReportAt        time.Time
	reported            bool
	failuresSinceReport int64
}

func newBatchExporter(config exporterConfig) *batchExporter {
	if config.client == nil {
		config.client = &http.Client{
			Transport: &http.Transport{
				// Exports go straight to the approved endpoint, never through a proxy.
				Proxy:               nil,
				MaxIdleConnsPerHost: 2,
				IdleConnTimeout:     90 * time.Second,
				TLSHandshakeTimeout: MaxExportTimeout,
			},
			// The headers hold a credential for the approved endpoint only.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	exports, cancel := context.WithCancel(context.Background())
	exporter := &batchExporter{
		config:        config,
		wake:          make(chan struct{}, 1),
		full:          make(chan struct{}, 1),
		stop:          make(chan struct{}),
		done:          make(chan struct{}),
		exports:       exports,
		cancelExports: cancel,
	}
	go exporter.run()

	return exporter
}

func signal(channel chan struct{}) {
	select {
	case channel <- struct{}{}:
	default:
	}
}

func (exporter *batchExporter) enqueue(level Level, event protocol.Event, at time.Time) {
	record := newLogRecord(level, event, at)

	exporter.mu.Lock()
	if exporter.closed || len(exporter.queue) >= maxQueueSize {
		exporter.mu.Unlock()

		return
	}
	exporter.queue = append(exporter.queue, record)
	queued := len(exporter.queue)
	exporter.mu.Unlock()

	if queued == 1 {
		signal(exporter.wake)
	}
	if queued >= maxExportBatchSize {
		signal(exporter.full)
	}
}

// takeBatch removes up to one batch from the front of the queue.
func (exporter *batchExporter) takeBatch() []logRecord {
	exporter.mu.Lock()
	defer exporter.mu.Unlock()

	count := min(len(exporter.queue), maxExportBatchSize)
	if count == 0 {
		return nil
	}
	batch := make([]logRecord, count)
	copy(batch, exporter.queue)
	exporter.queue = append(exporter.queue[:0], exporter.queue[count:]...)

	return batch
}

func (exporter *batchExporter) queued() int {
	exporter.mu.Lock()
	defer exporter.mu.Unlock()

	return len(exporter.queue)
}

// run is the worker: it waits for a record, gives it the batch delay to
// collect company unless a whole batch is already waiting, exports one batch,
// and repeats. A stop flushes everything queued and ends it.
func (exporter *batchExporter) run() {
	defer close(exporter.done)

	for {
		if exporter.queued() == 0 {
			select {
			case <-exporter.wake:
			case <-exporter.stop:
				exporter.flushAll()

				return
			}
		}

		if exporter.queued() < maxExportBatchSize {
			timer := time.NewTimer(exporter.config.delay)
		waiting:
			for {
				select {
				case <-timer.C:
					break waiting
				case <-exporter.full:
					// A signal left over from the batch before says nothing
					// about this one.
					if exporter.queued() >= maxExportBatchSize {
						timer.Stop()

						break waiting
					}
				case <-exporter.stop:
					timer.Stop()
					exporter.flushAll()

					return
				}
			}
		}

		exporter.exportBatch(exporter.takeBatch())
	}
}

func (exporter *batchExporter) flushAll() {
	for {
		batch := exporter.takeBatch()
		if batch == nil || exporter.exports.Err() != nil {
			return
		}
		exporter.exportBatch(batch)
	}
}

func (exporter *batchExporter) shutdown(ctx context.Context) error {
	exporter.stopOnce.Do(func() {
		exporter.mu.Lock()
		exporter.closed = true
		exporter.mu.Unlock()
		close(exporter.stop)
	})

	select {
	case <-exporter.done:
		return nil
	case <-ctx.Done():
		exporter.cancelExports()
		<-exporter.done

		return ctx.Err()
	}
}

func (exporter *batchExporter) exportBatch(batch []logRecord) {
	if len(batch) == 0 {
		return
	}
	if err := exporter.export(batch); err == nil {
		return
	}

	// Only the worker goroutine exports, so the failure counters need no lock.
	exporter.failuresSinceReport++
	now := exporter.config.now()
	if exporter.reported && now.Sub(exporter.lastReportAt) < failureReportInterval {
		return
	}
	exporter.config.report(exporter.failuresSinceReport)
	exporter.failuresSinceReport = 0
	exporter.lastReportAt = now
	exporter.reported = true
}

// errExportRefused is an answer that was not a success. It carries only the
// status class, never the body.
var errExportRefused = errors.New("the OTLP endpoint refused the export")

func retryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusBadGateway ||
		status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// export posts one batch, gzip-compressed. Like the SDK's exporter, it resends
// a batch the endpoint throttled or could not take, or that never arrived,
// with a growing pause, until the export's time limit.
func (exporter *batchExporter) export(batch []logRecord) error {
	payload, err := json.Marshal(exportRequest{ResourceLogs: []resourceLogs{{
		Resource: resource{Attributes: exporter.config.resource},
		ScopeLogs: []scopeLogs{{
			Scope:      scope{Name: ServiceName, Version: exporter.config.version},
			LogRecords: batch,
		}},
	}}})
	if err != nil {
		return err
	}

	// Batches of JSON log records compress several-fold.
	var body bytes.Buffer
	compressor := gzip.NewWriter(&body)
	if _, err := compressor.Write(payload); err != nil {
		return err
	}
	if err := compressor.Close(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(exporter.exports, exporter.config.destination.Timeout)
	defer cancel()

	var lastErr error
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			pause := time.Duration(float64(retryBackoff) * math.Pow(1.5, float64(attempt-1)))
			select {
			case <-ctx.Done():
				return lastErr
			case <-time.After(pause):
			}
		}

		retryable, err := exporter.post(ctx, body.Bytes())
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable || ctx.Err() != nil {
			return lastErr
		}
	}
}

// post sends one export request and reports whether a failure is worth resending.
func (exporter *batchExporter) post(ctx context.Context, body []byte) (retryable bool, err error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, exporter.config.destination.Endpoint, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	for _, header := range exporter.config.destination.Headers {
		request.Header.Set(header.Name, header.Value)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Content-Encoding", "gzip")
	request.Header.Set("User-Agent", ServiceName)

	response, err := exporter.config.client.Do(request)
	if err != nil {
		return true, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64*1024))

	if response.StatusCode >= 200 && response.StatusCode <= 299 {
		return false, nil
	}

	return retryableStatus(response.StatusCode), errExportRefused
}
