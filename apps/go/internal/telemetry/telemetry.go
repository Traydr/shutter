// Package telemetry is Control's operational log: allowlisted events as one
// JSON line each on stdout, and the same events to an OTLP/HTTP log endpoint
// when one is configured and approved.
package telemetry

import (
	"context"

	"shutter/internal/protocol"
)

// Level is an event's severity. Railway reads it from the line's `level`.
type Level string

const (
	Info  Level = "info"
	Error Level = "error"
)

// Logger emits operational events. Emit never blocks on the network and never
// fails; an event is sanitized before it reaches any sink.
type Logger interface {
	Emit(level Level, event protocol.Event)
	// Shutdown flushes what is queued for export. It is safe to call twice.
	Shutdown(ctx context.Context) error
}
