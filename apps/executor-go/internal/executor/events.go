package executor

import (
	"encoding/json"
	"io"
	"os"
	"sync"

	"shutter/executor/internal/protocol"
)

// EventLog writes each sanitized event as a single JSON line, so Railway keeps
// it whole and reads its level.
type EventLog struct {
	mu   sync.Mutex
	info io.Writer
	fail io.Writer
}

// NewEventLog logs info events to info and error events to fail.
func NewEventLog(info io.Writer, fail io.Writer) *EventLog {
	return &EventLog{info: info, fail: fail}
}

// StandardEventLog logs info events to stdout and error events to stderr.
func StandardEventLog() *EventLog { return NewEventLog(os.Stdout, os.Stderr) }

// Info logs an event at the info level.
func (log *EventLog) Info(event protocol.Event) { log.write(log.info, "info", event) }

// Error logs an event at the error level.
func (log *EventLog) Error(event protocol.Event) { log.write(log.fail, "error", event) }

func (log *EventLog) write(out io.Writer, level string, event protocol.Event) {
	event.Level = level
	line, err := json.Marshal(event.Sanitize())
	if err != nil {
		return
	}

	log.mu.Lock()
	defer log.mu.Unlock()
	_, _ = out.Write(append(line, '\n'))
}
