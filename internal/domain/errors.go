package domain

import (
	"errors"
	"time"
)

// Domain errors mapped to API responses.
var (
	ErrNotFound      = errors.New("avatar not found")
	ErrForbidden     = errors.New("forbidden")
	ErrInvalidFormat = errors.New("invalid file format")
	ErrTooLarge      = errors.New("file too large")
	ErrInvalidParam  = errors.New("invalid parameter")
	// ErrIncompleteUpload means the request body ended or broke before the file was read.
	ErrIncompleteUpload = errors.New("incomplete upload")
	// ErrUnavailable means a dependency is failing and calls to it are suspended for a while.
	ErrUnavailable = errors.New("service temporarily unavailable")
)

// UnavailableError is ErrUnavailable for a known dependency, with the time after which calls
// to it are tried again.
type UnavailableError struct {
	Dependency string
	RetryAfter time.Duration
	Err        error
}

func (e *UnavailableError) Error() string {
	msg := ErrUnavailable.Error()
	if e.Dependency != "" {
		msg += ": " + e.Dependency
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Unwrap makes the error match both ErrUnavailable and its cause.
func (e *UnavailableError) Unwrap() []error {
	if e.Err == nil {
		return []error{ErrUnavailable}
	}
	return []error{ErrUnavailable, e.Err}
}

// IsClientError reports whether err is caused by the request rather than by a failure of the service.
func IsClientError(err error) bool {
	for _, target := range []error{ErrNotFound, ErrForbidden, ErrInvalidFormat, ErrTooLarge, ErrInvalidParam, ErrIncompleteUpload} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// Outcome is how an operation ended, as reported to monitoring.
type Outcome string

// Outcomes: rejected is a client error such as a bad file, error is a failure of the service,
// skipped is a repeated broker message that needed no work.
const (
	OutcomeSuccess  Outcome = "success"
	OutcomeRejected Outcome = "rejected"
	OutcomeError    Outcome = "error"
	OutcomeSkipped  Outcome = "skipped"
)

// Outcomes lists the outcomes of API operations.
var Outcomes = []Outcome{OutcomeSuccess, OutcomeRejected, OutcomeError}

// MessageOutcomes lists the outcomes of broker messages handled by the worker.
var MessageOutcomes = []Outcome{OutcomeSuccess, OutcomeError, OutcomeSkipped}

// OutcomeOf classifies the error an operation returned.
func OutcomeOf(err error) Outcome {
	switch {
	case err == nil:
		return OutcomeSuccess
	case IsClientError(err):
		return OutcomeRejected
	default:
		return OutcomeError
	}
}
