package control

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	errUnknownProblem = errors.New("control: unknown problem code")
	errStagePanicked  = errors.New("control: a shutdown stage panicked")
)

// The three ways a JSON request body is refused. Their messages are the ones
// the admin routes return as a problem's detail; they describe the request's
// form and repeat none of its content.
var (
	// ErrContentType reports a body that does not declare application/json.
	ErrContentType = errors.New("the request body must be application/json")
	// ErrBodyInvalid reports a body that is not one JSON document, or that could not be read.
	ErrBodyInvalid = errors.New("the request body is not valid JSON")
	// ErrBodyTooLarge reports a body past MaxBodyBytes. It is an ErrBodyInvalid
	// to every caller that does not ask for it by name.
	ErrBodyTooLarge = fmt.Errorf("%w: it is too large", ErrBodyInvalid)
)

var errorTypePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)

// ErrorTypePanic is the error type an event carries for a recovered panic.
const ErrorTypePanic = "Panic"

// ErrorType names an error for an operational event by its Go type alone, such
// as `registry.Error`, never by its message. An error wrapped with fmt.Errorf
// is named by what it wraps. A type whose name does not fit an event field is
// reported as "Error".
func ErrorType(err error) string {
	if err == nil {
		return "Error"
	}

	name := typeName(err)
	// fmt's wrappers say nothing; the error they wrap names the fault.
	for strings.HasPrefix(name, "fmt.") {
		wrapped := errors.Unwrap(err)
		if wrapped == nil {
			break
		}
		err, name = wrapped, typeName(wrapped)
	}
	if !errorTypePattern.MatchString(name) {
		return "Error"
	}

	return name
}

func typeName(err error) string {
	return strings.TrimLeft(fmt.Sprintf("%T", err), "*")
}
