package protocol

// ErrorCode is a stable protocol failure code. A service maps it to a response;
// the message beside it is for tests and debugging and is never logged or returned.
type ErrorCode string

const (
	CodeCapabilityMalformed   ErrorCode = "capability_malformed"
	CodeCapabilityTooLarge    ErrorCode = "capability_too_large"
	CodeUnknownVersion        ErrorCode = "unknown_version"
	CodeUnknownKey            ErrorCode = "unknown_key"
	CodeAuthenticationFailed  ErrorCode = "authentication_failed"
	CodeClaimsInvalid         ErrorCode = "claims_invalid"
	CodeCapabilityExpired     ErrorCode = "capability_expired"
	CodeCapabilityNotYetValid ErrorCode = "capability_not_yet_valid"
	CodeSpaceMismatch         ErrorCode = "space_mismatch"
	CodePurposeMismatch       ErrorCode = "purpose_mismatch"
	CodeKindMismatch          ErrorCode = "kind_mismatch"
	CodeSourceMismatch        ErrorCode = "source_mismatch"
	CodeLocatorNotAllowed     ErrorCode = "locator_not_allowed"
	CodeQueryInvalid          ErrorCode = "query_invalid"
	CodeSubmissionInvalid     ErrorCode = "submission_invalid"
	CodeRequestInvalid        ErrorCode = "request_invalid"
)

// Error is a refused protocol value: a capability, a claim set, a request body.
type Error struct {
	Code    ErrorCode
	Message string
}

func (err *Error) Error() string { return err.Message }

// Refuse builds a protocol Error.
func Refuse(code ErrorCode, message string) *Error {
	return &Error{Code: code, Message: message}
}
