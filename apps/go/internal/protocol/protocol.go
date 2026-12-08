// Package protocol is the Executor's side of the Shutter v1 protocol: the claim
// Control hands out, the Source Locator allowlist, and the operational events an
// Executor may log. The TypeScript source of truth is packages/protocol; the
// vectors in testdata/fixtures.json are generated from it and pin this port.
package protocol

// Version is the protocol version every fingerprint and route carries.
const Version = "v1"

// WakeRoute is the Executor route Control wakes it with: one invocation per authenticated POST.
const WakeRoute = "/internal/v1/run-once"

// MasterPreviewMaxDimension is the longest edge of a Master Preview, in pixels.
const MasterPreviewMaxDimension = 1920

// SourceLocatorMaxBytes is the longest Source Locator the protocol accepts.
const SourceLocatorMaxBytes = 4 * 1024

// PreviewKind names an Executor kind.
type PreviewKind string

const (
	KindVideo PreviewKind = "video"
	KindPDF   PreviewKind = "pdf"
)

// InvocationResult is what one Executor Invocation did.
type InvocationResult string

const (
	// ResultProcessed means the invocation settled one claimed job.
	ResultProcessed InvocationResult = "processed"
	// ResultIdle means there was no job to claim.
	ResultIdle InvocationResult = "idle"
)

// FailureCode is a stable Preview Job failure code.
type FailureCode string

const (
	FailureSourceExpired        FailureCode = "source_expired"
	FailureAttemptsExhausted    FailureCode = "attempts_exhausted"
	FailureSourceMissing        FailureCode = "source_missing"
	FailureUnsupportedMedia     FailureCode = "unsupported_media"
	FailureSourceTooLarge       FailureCode = "source_too_large"
	FailureSourceCorrupt        FailureCode = "source_corrupt"
	FailurePDFPasswordProtected FailureCode = "pdf_password_protected"
	FailureConfigurationError   FailureCode = "configuration_error"
	FailureInternalInvariant    FailureCode = "internal_invariant"
)

var jobFailureCodes = map[FailureCode]struct{}{
	FailureSourceExpired:        {},
	FailureAttemptsExhausted:    {},
	FailureSourceMissing:        {},
	FailureUnsupportedMedia:     {},
	FailureSourceTooLarge:       {},
	FailureSourceCorrupt:        {},
	FailurePDFPasswordProtected: {},
	FailureConfigurationError:   {},
	FailureInternalInvariant:    {},
}

// ProcessingFailure is a job failure with a stable code. Its message is for
// tests and debugging only and is never logged or sent to Control.
type ProcessingFailure struct {
	Code      FailureCode
	Message   string
	Retryable bool
}

func (failure *ProcessingFailure) Error() string { return failure.Message }

// Terminal builds a failure Control must not retry.
func Terminal(code FailureCode, message string) *ProcessingFailure {
	return &ProcessingFailure{Code: code, Message: message}
}

// Retryable builds a failure Control may retry.
func Retryable(code FailureCode, message string) *ProcessingFailure {
	return &ProcessingFailure{Code: code, Message: message, Retryable: true}
}
