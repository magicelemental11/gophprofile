package breaker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/magicelemental11/gophprofile/internal/domain"
)

var errDown = errors.New("connection refused")

func newBreaker(t *testing.T) *Breaker {
	t.Helper()
	return New("s3", Settings{Logger: slog.New(slog.DiscardHandler)})
}

func fail(b *Breaker, n int, err error) {
	for range n {
		_ = b.Do(func() error { return err })
	}
}

func TestOpensAfterConsecutiveFailures(t *testing.T) {
	b := newBreaker(t)
	fail(b, 4, errDown)
	assert.Equal(t, StateClosed, b.State())

	fail(b, 1, errDown)
	assert.Equal(t, StateOpen, b.State())

	called := false
	err := b.Do(func() error { called = true; return nil })
	assert.False(t, called)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	assert.Contains(t, err.Error(), "s3")
}

func TestOpensOnFailureRatio(t *testing.T) {
	b := newBreaker(t)
	for range 3 {
		fail(b, 1, nil)
		fail(b, 1, errDown)
	}
	assert.Equal(t, StateOpen, b.State(), "3 failures of 6 requests is 50%")
}

func TestFailureRatioIgnoresUnfinishedCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBreaker(t)
		release := make(chan struct{})
		defer close(release)
		for range 8 {
			go func() { _ = b.Do(func() error { <-release; return nil }) }()
		}
		synctest.Wait()

		for range 2 {
			fail(b, 1, nil)
			fail(b, 1, errDown)
		}
		require.Equal(t, StateClosed, b.State(), "only four calls completed")
		fail(b, 1, context.Canceled)
		require.Equal(t, StateClosed, b.State())
		fail(b, 1, errDown)
		require.Equal(t, StateOpen, b.State(), "three of five completed calls failed before any pending call returned")
	})
}

func TestFewRequestsDoNotOpen(t *testing.T) {
	b := newBreaker(t)
	fail(b, 1, nil)
	fail(b, 3, errDown)
	assert.Equal(t, StateClosed, b.State(), "75% failures but 4 requests is below the minimum")
}

func TestWindowForgetsOldFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBreaker(t)
		fail(b, 1, nil)
		fail(b, 3, errDown)
		time.Sleep(11 * time.Second)
		fail(b, 1, nil)
		fail(b, 2, errDown)
		assert.Equal(t, StateClosed, b.State(), "5 failures of 7 requests, but 4 of them left the window")
	})
}

func TestWindowRollsAcrossBoundaries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBreaker(t)
		time.Sleep(7 * time.Second)
		fail(b, 3, errDown)
		time.Sleep(5 * time.Second)
		fail(b, 2, errDown)
		assert.Equal(t, StateOpen, b.State())
	})
}

func TestSlowFailuresOpenRegardlessOfWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBreaker(t)
		for range 5 {
			_ = b.Do(func() error { time.Sleep(4 * time.Second); return errDown })
		}
		assert.Equal(t, StateOpen, b.State())
	})
}

func TestSuccessResetsConsecutiveFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBreaker(t)
		for range 4 {
			_ = b.Do(func() error { time.Sleep(4 * time.Second); return errDown })
		}
		fail(b, 1, nil)
		time.Sleep(11 * time.Second)
		fail(b, 4, errDown)
		assert.Equal(t, StateClosed, b.State())
	})
}

func TestClientErrorsAndCancellationDoNotOpen(t *testing.T) {
	b := newBreaker(t)
	fail(b, 10, fmt.Errorf("get key: %w", domain.ErrNotFound))
	fail(b, 10, fmt.Errorf("get key: %w", domain.ErrInvalidParam))
	fail(b, 10, fmt.Errorf("put key: %w", context.Canceled))
	assert.Equal(t, StateClosed, b.State())

	fail(b, 4, errDown)
	fail(b, 1, context.Canceled)
	fail(b, 1, errDown)
	assert.Equal(t, StateOpen, b.State(), "cancellation must not reset the run of failures")
}

func TestDeadlineCountsAsFailure(t *testing.T) {
	b := newBreaker(t)
	fail(b, 5, fmt.Errorf("put key: %w", context.DeadlineExceeded))
	assert.Equal(t, StateOpen, b.State())
}

func TestHalfOpenClosesAfterSuccesses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBreaker(t)
		fail(b, 5, errDown)
		time.Sleep(14 * time.Second)
		assert.Equal(t, StateOpen, b.State())
		time.Sleep(2 * time.Second)
		assert.Equal(t, StateHalfOpen, b.State())

		fail(b, 2, nil)
		assert.Equal(t, StateHalfOpen, b.State())
		fail(b, 1, nil)
		assert.Equal(t, StateClosed, b.State())
	})
}

func TestLateSuccessDoesNotResetNewFailureStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBreaker(t)
		release, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			_ = b.Do(func() error { <-release; return nil })
		}()
		synctest.Wait()

		fail(b, 5, errDown)
		time.Sleep(16 * time.Second)
		fail(b, 3, nil)
		for range 4 {
			time.Sleep(11 * time.Second)
			fail(b, 1, errDown)
		}
		assert.Equal(t, StateClosed, b.State())

		close(release)
		<-done
		time.Sleep(11 * time.Second)
		fail(b, 1, errDown)
		assert.Equal(t, StateOpen, b.State())
	})
}

func TestHalfOpenReopensOnFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBreaker(t)
		fail(b, 5, errDown)
		time.Sleep(16 * time.Second)
		fail(b, 1, nil)
		fail(b, 1, errDown)
		assert.Equal(t, StateOpen, b.State())
	})
}

func TestHalfOpenLimitsConcurrentProbes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBreaker(t)
		fail(b, 5, errDown)
		time.Sleep(16 * time.Second)

		release := make(chan struct{})
		for range 3 {
			go func() { _ = b.Do(func() error { <-release; return nil }) }()
		}
		synctest.Wait()
		err := b.Do(func() error { return nil })
		require.ErrorIs(t, err, domain.ErrUnavailable)
		close(release)
	})
}

func TestRejectionCarriesTimeout(t *testing.T) {
	b := New("s3", Settings{Timeout: 30 * time.Second, Logger: slog.New(slog.DiscardHandler)})
	fail(b, 5, errDown)

	err := b.Do(func() error { return nil })
	var ue *domain.UnavailableError
	require.ErrorAs(t, err, &ue)
	assert.Equal(t, "s3", ue.Dependency)
	assert.Equal(t, 30*time.Second, ue.RetryAfter)
}

func TestCall(t *testing.T) {
	b := newBreaker(t)
	v, err := Call(b, func() (string, error) { return "etag", nil })
	require.NoError(t, err)
	assert.Equal(t, "etag", v)

	fail(b, 5, errDown)
	v, err = Call(b, func() (string, error) { return "etag", nil })
	require.ErrorIs(t, err, domain.ErrUnavailable)
	assert.Empty(t, v)
}

func TestNilBreakerPassesCallsThrough(t *testing.T) {
	var b *Breaker
	v, err := Call(b, func() (int, error) { return 7, errDown })
	assert.Equal(t, 7, v)
	assert.ErrorIs(t, err, errDown)
}

func TestLogsEachTransitionOnce(t *testing.T) {
	var buf strings.Builder
	b := New("broker", Settings{Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	fail(b, 20, errDown)

	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "\n"), out)
	assert.Contains(t, out, "level=WARN")
	assert.Contains(t, out, "breaker=broker")
	assert.Contains(t, out, "to=open")
}

func TestCollector(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s3, broker := newBreaker(t), New("broker", Settings{Logger: slog.New(slog.DiscardHandler)})
		reg := prometheus.NewPedanticRegistry()
		require.NoError(t, reg.Register(NewCollector(s3, broker)))

		fail(s3, 5, errDown)
		time.Sleep(16 * time.Second)

		expected := `
# HELP circuit_breaker_state State of the circuit breaker: 0 closed, 1 half-open, 2 open.
# TYPE circuit_breaker_state gauge
circuit_breaker_state{name="broker"} 0
circuit_breaker_state{name="s3"} 1
# HELP circuit_breaker_transitions_total Circuit breaker state changes by the state entered.
# TYPE circuit_breaker_transitions_total counter
circuit_breaker_transitions_total{name="broker",to="closed"} 0
circuit_breaker_transitions_total{name="broker",to="half-open"} 0
circuit_breaker_transitions_total{name="broker",to="open"} 0
circuit_breaker_transitions_total{name="s3",to="closed"} 0
circuit_breaker_transitions_total{name="s3",to="half-open"} 1
circuit_breaker_transitions_total{name="s3",to="open"} 1
`
		require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(expected)))
	})
}
