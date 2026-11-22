// Package breaker stops calls to a failing dependency for a while, so that requests fail fast
// instead of waiting for timeouts, and lets a few calls through to see whether it recovered.
package breaker

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/sony/gobreaker/v2"

	"github.com/magicelemental11/gophprofile/internal/domain"
)

// State is the state of a breaker.
type State = gobreaker.State

// States of a breaker.
const (
	StateClosed   = gobreaker.StateClosed
	StateHalfOpen = gobreaker.StateHalfOpen
	StateOpen     = gobreaker.StateOpen
)

var states = [...]State{StateClosed, StateHalfOpen, StateOpen}

func metricValue(s State) int {
	return slices.Index(states[:], s)
}

// Settings tune a breaker; zero fields take the defaults.
type Settings struct {
	// Window is the rolling period, in 10 buckets, over which failures are counted while closed (10s).
	Window time.Duration
	// MinRequests is how many requests in the window are needed before FailureRatio applies (5).
	MinRequests uint32
	// FailureRatio of failed requests in the window opens the breaker (0.5).
	FailureRatio float64
	// ConsecutiveFailures open the breaker however long the calls took (5).
	ConsecutiveFailures uint32
	// Timeout is how long the breaker stays open before letting probe requests through (15s).
	Timeout time.Duration
	// MaxRequests is how many probe requests are let through while half-open; that many
	// successes in a row close the breaker (3).
	MaxRequests uint32
	// Logger receives state changes; slog.Default by default.
	Logger *slog.Logger
}

const windowBuckets = 10

// Default settings.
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
	cb          *gobreaker.CircuitBreaker[any]
	failures    atomic.Uint32
	transitions [len(states)]atomic.Uint64
}

// New returns a closed breaker. Client errors such as a missing object count as successful
// calls, canceled calls are not counted.
func New(name string, s Settings) *Breaker {
	s = withDefaults(s)
	b := &Breaker{name: name, timeout: s.Timeout}
	b.cb = gobreaker.NewCircuitBreaker[any](gobreaker.Settings{
		Name:         name,
		MaxRequests:  s.MaxRequests,
		Interval:     s.Window,
		BucketPeriod: s.Window / windowBuckets,
		Timeout:      s.Timeout,
		ReadyToTrip: func(c gobreaker.Counts) bool {
			if b.failures.Load() >= s.ConsecutiveFailures {
				return true
			}
			requests := c.Requests - c.TotalExclusions
			return requests >= s.MinRequests && float64(c.TotalFailures) >= s.FailureRatio*float64(requests)
		},
		OnStateChange: func(name string, from, to State) {
			b.failures.Store(0)
			b.transitions[metricValue(to)].Add(1)
			level := slog.LevelInfo
			if to == StateOpen {
				level = slog.LevelWarn
			}
			s.Logger.Log(context.Background(), level, "circuit breaker state changed",
				slog.String("breaker", name), slog.String("from", from.String()), slog.String("to", to.String()))
		},
		IsSuccessful: isSuccessful,
		IsExcluded:   isExcluded,
	})
	return b
}

func isSuccessful(err error) bool {
	return err == nil || domain.IsClientError(err)
}

func isExcluded(err error) bool {
	return errors.Is(err, context.Canceled)
}

func (b *Breaker) record(err error) {
	switch {
	case isExcluded(err):
	case isSuccessful(err):
		b.failures.Store(0)
	default:
		b.failures.Add(1)
	}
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

// Call is Do for a function returning a value.
func Call[T any](b *Breaker, fn func() (T, error)) (T, error) {
	if b == nil {
		return fn()
	}
	var v T
	_, err := b.cb.Execute(func() (any, error) {
		var err error
		v, err = fn()
		b.record(err)
		return nil, err
	})
	if errors.Is(err, gobreaker.ErrOpenState) || errors.Is(err, gobreaker.ErrTooManyRequests) {
		var zero T
		return zero, &domain.UnavailableError{Dependency: b.name, RetryAfter: b.timeout, Err: err}
	}
	return v, err
}
