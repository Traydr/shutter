package protocol

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"regexp"
	"strings"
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
	Count               *int64 `json:"count,omitempty"`
	RequestID           string `json:"requestId,omitempty"`
	HTTPMethod          string `json:"httpMethod,omitempty"`
	HTTPRoute           string `json:"httpRoute,omitempty"`
	HTTPStatusCode      int    `json:"httpStatusCode,omitempty"`
	ErrorType           string `json:"errorType,omitempty"`
	// Features names the optional features a service could not enable at boot,
	// as `feature=VAR,VAR feature=VAR`: identifiers only, never values.
	Features string `json:"features,omitempty"`
}

var (
	errorTypePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
	hashPattern      = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

var (
	requestIDPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	httpMethodPattern = regexp.MustCompile(`^[A-Z]{1,16}$`)
	featureEntry      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}=[A-Z][A-Z0-9_]{0,63}(?:,[A-Z][A-Z0-9_]{0,63})*$`)
)

// wellFormedFeatures accepts from one to 32 space-separated `feature=VAR,VAR` entries.
func wellFormedFeatures(value string) bool {
	entries := strings.Split(value, " ")
	if len(entries) > 32 {
		return false
	}
	for _, entry := range entries {
		if !featureEntry.MatchString(entry) {
			return false
		}
	}

	return true
}

// UnmatchedRoute is the route template of a request no route served.
const UnmatchedRoute = "<unmatched>"

// operationalEvents is every event name a Shutter service may log.
var operationalEvents = map[string]struct{}{
	"edge.delivery":                          {},
	"edge.source_delivery":                   {},
	"edge.failure":                           {},
	"control.job.submitted":                  {},
	"control.dispatch.failed":                {},
	"control.executor.delegated":             {},
	"control.job.completed":                  {},
	"control.job.failed":                     {},
	"control.purge.completed":                {},
	"control.purge.failed":                   {},
	"control.recovery.completed":             {},
	"control.recovery.failed":                {},
	"control.registry.keys_excluded":         {},
	"control.http.completed":                 {},
	"control.optimize.failed":                {},
	"control.optimize.delegated":             {},
	"control.service.started":                {},
	"control.service.features":               {},
	"control.service.stopping":               {},
	"control.service.failed":                 {},
	"control.telemetry.configuration_failed": {},
	"control.telemetry.export_failed":        {},
	"executor.claimed":                       {},
	"executor.completed":                     {},
	"executor.stale_completion":              {},
	"executor.failed":                        {},
	"executor.heartbeat_failed":              {},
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

// Sanitize reduces an event to its allowlisted, well-formed fields. An unknown
// event name becomes the same failure record the TypeScript services log for one.
func (event Event) Sanitize() Event {
	if _, known := operationalEvents[event.Event]; !known {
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
	clean.Count = nonNegative(event.Count)
	if requestIDPattern.MatchString(event.RequestID) {
		clean.RequestID = event.RequestID
	}
	if httpMethodPattern.MatchString(event.HTTPMethod) {
		clean.HTTPMethod = event.HTTPMethod
	}
	if event.HTTPRoute == UnmatchedRoute || IsControlRoute(event.HTTPRoute) {
		clean.HTTPRoute = event.HTTPRoute
	}
	if event.HTTPStatusCode >= 100 && event.HTTPStatusCode <= 599 {
		clean.HTTPStatusCode = event.HTTPStatusCode
	}
	if wellFormedFeatures(event.Features) {
		clean.Features = event.Features
	}
	if errorTypePattern.MatchString(event.ErrorType) {
		clean.ErrorType = event.ErrorType
	}

	return clean
}
