// Package breaker stops calls to a failing dependency for a while, so that requests fail fast
// instead of waiting for timeouts, and lets a few calls through to see whether it recovered.
package breaker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/sony/gobreaker/v2"

	"github.com/magicelemental11/gophprofile/internal/domain"
)

// State describes whether the breaker admits new calls.
type State = gobreaker.State

// A closed breaker admits traffic, a half-open breaker admits probes, and an open breaker rejects calls.
const (
	StateClosed   = gobreaker.StateClosed
	StateHalfOpen = gobreaker.StateHalfOpen
	StateOpen     = gobreaker.StateOpen
)

var states = [...]State{StateClosed, StateHalfOpen, StateOpen}

func metricValue(s State) int {
	return slices.Index(states[:], s)
}

// Settings tunes failure detection and recovery probes.
type Settings struct {
	// Window is split into ten buckets for rolling failure counts while closed.
	Window time.Duration
	// MinRequests is the number of completed, non-excluded calls needed before FailureRatio applies.
	MinRequests  uint32
	FailureRatio float64
	// ConsecutiveFailures can span windows and trip the breaker before MinRequests is reached.
	ConsecutiveFailures uint32
	// Timeout is how long the breaker stays open before letting probe requests through.
	Timeout time.Duration
	// MaxRequests caps half-open probes; that many successes in a row close the breaker.
	MaxRequests uint32
	// Logger receives state changes; slog.Default by default.
	Logger *slog.Logger
}

const windowBuckets = 10

// Defaults used by New when callers leave settings unset.
const (
	DefaultWindow              = 10 * time.Second
	DefaultMinRequests         = 5
	DefaultFailureRatio        = 0.5
	DefaultConsecutiveFailures = 5
	DefaultTimeout             = 15 * time.Second
	DefaultMaxRequests         = 3
)

// Breaker guards calls to one dependency. A nil Breaker passes every call through.
type Breaker struct {
	name        string
	timeout     time.Duration
	cb          *gobreaker.TwoStepCircuitBreaker[struct{}]
	failures    uint32
	transitions [len(states)]atomic.Uint64
}

// New returns a closed breaker. Client errors such as a missing object count as successful
// calls, canceled calls are not counted.
func New(name string, s Settings) *Breaker {
	s = withDefaults(s)
	b := &Breaker{name: name, timeout: s.Timeout}
	b.cb = gobreaker.NewTwoStepCircuitBreaker[struct{}](gobreaker.Settings{
		Name:         name,
		MaxRequests:  s.MaxRequests,
		Interval:     s.Window,
		BucketPeriod: s.Window / windowBuckets,
		Timeout:      s.Timeout,
		ReadyToTrip: func(c gobreaker.Counts) bool {
			if b.failures >= s.ConsecutiveFailures {
				return true
			}
			completed := c.TotalSuccesses + c.TotalFailures
			return completed >= s.MinRequests && float64(c.TotalFailures) >= s.FailureRatio*float64(completed)
		},
		OnStateChange: func(name string, from, to State) {
			b.failures = 0
			b.transitions[metricValue(to)].Add(1)
			level := slog.LevelInfo
			if to == StateOpen {
				level = slog.LevelWarn
			}
			s.Logger.Log(context.Background(), level, "circuit breaker state changed",
				slog.String("breaker", name), slog.String("from", from.String()), slog.String("to", to.String()))
		},
		IsSuccessful: func(err error) bool {
			if isSuccessful(err) {
				b.failures = 0
				return true
			}
			b.failures++
			return false
		},
		IsExcluded: isExcluded,
	})
	return b
}

func isSuccessful(err error) bool {
	return err == nil || domain.IsClientError(err)
}

func isExcluded(err error) bool {
	return errors.Is(err, context.Canceled)
}

func withDefaults(s Settings) Settings {
	if s.Window <= 0 {
		s.Window = DefaultWindow
	}
	if s.MinRequests == 0 {
		s.MinRequests = DefaultMinRequests
	}
	if s.FailureRatio <= 0 {
		s.FailureRatio = DefaultFailureRatio
	}
	if s.ConsecutiveFailures == 0 {
		s.ConsecutiveFailures = DefaultConsecutiveFailures
	}
	if s.Timeout <= 0 {
		s.Timeout = DefaultTimeout
	}
	if s.MaxRequests == 0 {
		s.MaxRequests = DefaultMaxRequests
	}
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	return s
}

// State returns the current state; an open breaker whose timeout passed becomes half-open.
func (b *Breaker) State() State {
	return b.cb.State()
}

// Do runs fn unless the breaker rejects the call with a *domain.UnavailableError.
func (b *Breaker) Do(fn func() error) error {
	_, err := Call(b, func() (struct{}, error) { return struct{}{}, fn() })
	return err
}

// Allow starts an operation whose outcome is not yet known. Call the returned
// completion function exactly once, with nil for success.
func (b *Breaker) Allow() (func(error), error) {
	if b == nil {
		return func(error) {}, nil
	}
	done, err := b.cb.Allow()
	if err != nil {
		return nil, &domain.UnavailableError{Dependency: b.name, RetryAfter: b.timeout, Err: err}
	}
	return done, nil
}

// Call is Do for a function returning a value.
func Call[T any](b *Breaker, fn func() (T, error)) (value T, err error) {
	if b == nil {
		return fn()
	}
	done, err := b.Allow()
	if err != nil {
		return value, err
	}
	defer func() {
		if p := recover(); p != nil {
			done(fmt.Errorf("%v", p))
			panic(p)
		}
		done(err)
	}()
	return fn()
}
