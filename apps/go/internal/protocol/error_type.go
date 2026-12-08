package protocol

import (
	"context"
	"errors"
	"net"
)

// TypedError is an error that names its own class for the log. The name must
// be an identifier-like word; anything else is logged as "Error".
type TypedError interface {
	error
	ErrorType() string
}

func operationalErrorType(err error) string {
	if err == nil {
		return "NonErrorThrown"
	}

	var typed TypedError
	if errors.As(err, &typed) {
		if name := typed.ErrorType(); errorTypePattern.MatchString(name) {
			return name
		}

		return "Error"
	}

	var refused *Error
	var policy *PolicyError
	var template *TemplateError
	var edge *EdgeConfigError
	var network net.Error

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "TimeoutError"
	case errors.Is(err, context.Canceled):
		return "AbortError"
	case errors.As(err, &refused):
		return "ProtocolError"
	case errors.As(err, &policy):
		return "SpacePolicyValidationError"
	case errors.As(err, &template):
		return "ResolverTemplateError"
	case errors.As(err, &edge):
		return "EdgeConfigValidationError"
	case errors.As(err, &network):
		if network.Timeout() {
			return "TimeoutError"
		}

		return "NetworkError"
	default:
		return "Error"
	}
}
