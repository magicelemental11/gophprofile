package domain

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestOutcomeOf(t *testing.T) {
	assert.Equal(t, OutcomeSuccess, OutcomeOf(nil))
	for _, err := range []error{ErrNotFound, ErrForbidden, ErrInvalidFormat, ErrTooLarge, ErrInvalidParam, fmt.Errorf("get: %w", ErrNotFound)} {
		assert.True(t, IsClientError(err), err)
		assert.Equal(t, OutcomeRejected, OutcomeOf(err), err)
	}
	for _, err := range []error{errors.New("db down"), fmt.Errorf("put: %w", ErrUnavailable)} {
		assert.False(t, IsClientError(err), err)
		assert.Equal(t, OutcomeError, OutcomeOf(err), err)
	}
}

func TestUnavailableError(t *testing.T) {
	cause := errors.New("circuit breaker is open")
	err := fmt.Errorf("put key: %w", &UnavailableError{Dependency: "s3", RetryAfter: 15 * time.Second, Err: cause})

	assert.ErrorIs(t, err, ErrUnavailable)
	assert.ErrorIs(t, err, cause)
	assert.Equal(t, OutcomeError, OutcomeOf(err))
	assert.Equal(t, "put key: service temporarily unavailable: s3: circuit breaker is open", err.Error())
	var ue *UnavailableError
	assert.ErrorAs(t, err, &ue)
	assert.Equal(t, 15*time.Second, ue.RetryAfter)
}
