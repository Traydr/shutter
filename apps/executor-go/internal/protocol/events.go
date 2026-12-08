package protocol

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"regexp"
)

// SourceFingerprint is the stable, non-reversible name of a Source in logs and
// cache keys: SHA-256 over the length-framed protocol version, Space, and Source ID.
func SourceFingerprint(spaceID, sourceID string) string {
	hash := sha256.New()
	for _, value := range []string{Version, spaceID, sourceID} {
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(value)))
		hash.Write(length[:])
		hash.Write([]byte(value))
	}

	return base64.RawURLEncoding.EncodeToString(hash.Sum(nil))
}

// ProcessingTokenFingerprint names an attempt in logs without revealing its token.
func ProcessingTokenFingerprint(processingToken string) string {
	return SourceFingerprint("processing-token", processingToken)
}

// Event is one operational event. Logging is allowlisted: an event carries only
// these fields, and Sanitize drops any whose value is not well-formed. It has no
// place for a path, query, header, body, locator, Source ID, or error message.
type Event struct {
	Level               string `json:"level"`
	Event               string `json:"event"`
	SourceHash          string `json:"sourceHash,omitempty"`
	ProcessingTokenHash string `json:"processingTokenHash,omitempty"`
	Kind                string `json:"kind,omitempty"`
	ExecutionCycle      *int64 `json:"executionCycle,omitempty"`
	AttemptNumber       *int64 `json:"attemptNumber,omitempty"`
	DurationMs          *int64 `json:"durationMs,omitempty"`
	Outcome             string `json:"outcome,omitempty"`
	FailureCode         string `json:"failureCode,omitempty"`
	HTTPStatusCode      int    `json:"httpStatusCode,omitempty"`
	ErrorType           string `json:"errorType,omitempty"`
}

var (
	errorTypePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
	hashPattern      = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

var executorEvents = map[string]struct{}{
	"executor.claimed":          {},
	"executor.completed":        {},
	"executor.stale_completion": {},
	"executor.failed":           {},
	"executor.heartbeat_failed": {},
}

var eventOutcomes = map[string]struct{}{
	"accepted": {}, "ready": {}, "failed": {}, "idle": {}, "busy": {},
}

func nonNegative(value *int64) *int64 {
	if value == nil || *value < 0 {
		return nil
	}

	return value
}

// Sanitize reduces an event to its allowlisted, well-formed fields. An event
// name an Executor does not own becomes the same failure record the TypeScript
// services log for an unknown event.
func (event Event) Sanitize() Event {
	if _, known := executorEvents[event.Event]; !known {
		return Event{
			Level:       event.Level,
			Event:       "control.service.failed",
			Outcome:     "failed",
			FailureCode: "service_unavailable",
			ErrorType:   "OperationalEventValidationError",
		}
	}

	clean := Event{Level: event.Level, Event: event.Event}
	if hashPattern.MatchString(event.SourceHash) {
		clean.SourceHash = event.SourceHash
	}
	if hashPattern.MatchString(event.ProcessingTokenHash) {
		clean.ProcessingTokenHash = event.ProcessingTokenHash
	}
	if event.Kind == string(KindVideo) || event.Kind == string(KindPDF) {
		clean.Kind = event.Kind
	}

	clean.ExecutionCycle = nonNegative(event.ExecutionCycle)
	clean.AttemptNumber = nonNegative(event.AttemptNumber)
	clean.DurationMs = nonNegative(event.DurationMs)
	if _, known := eventOutcomes[event.Outcome]; known {
		clean.Outcome = event.Outcome
	}

	_, jobFailure := jobFailureCodes[FailureCode(event.FailureCode)]
	if jobFailure || event.FailureCode == "service_unavailable" || event.FailureCode == "stale_attempt" {
		clean.FailureCode = event.FailureCode
	}
	if event.HTTPStatusCode >= 100 && event.HTTPStatusCode <= 599 {
		clean.HTTPStatusCode = event.HTTPStatusCode
	}
	if errorTypePattern.MatchString(event.ErrorType) {
		clean.ErrorType = event.ErrorType
	}

	return clean
}
