// Package errs classifies errors into the outcomes the CLI maps to exit codes.
package errs

import (
	"errors"
	"fmt"
)

// Kind is the class of a failure, reported as "code" in JSON errors.
type Kind string

const (
	// Refused: invalid usage, missing --yes, name already taken, unsafe target.
	Refused Kind = "refused"
	// Preflight: a read-only check against the Virtax cluster failed before mutation.
	Preflight Kind = "preflight"
	// Failed: an operation failed, possibly after cluster changes were started.
	Failed Kind = "failed"
)

// Error pairs a Kind with the underlying error.
type Error struct {
	Kind Kind
	Err  error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Refusedf constructs a Refused error.
func Refusedf(format string, a ...any) error {
	return &Error{Kind: Refused, Err: fmt.Errorf(format, a...)}
}

// Preflightf constructs a Preflight error.
func Preflightf(format string, a ...any) error {
	return &Error{Kind: Preflight, Err: fmt.Errorf(format, a...)}
}

// FailedError wraps err as a Failed error.
func FailedError(err error) error {
	return &Error{Kind: Failed, Err: err}
}

// KindOf returns the Kind of err; untyped errors default to Failed.
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return Failed
}

// ExitCode maps err to a process exit code: 0 ok, 2 refused/preflight, 1 failed.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	switch KindOf(err) {
	case Refused, Preflight:
		return 2
	}
	return 1
}
