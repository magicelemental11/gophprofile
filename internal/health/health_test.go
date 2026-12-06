package health

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type pingFunc func(ctx context.Context) error

func (f pingFunc) Ping(ctx context.Context) error { return f(ctx) }

var (
	ok      = pingFunc(func(context.Context) error { return nil })
	failing = pingFunc(func(context.Context) error { return errors.New("connection refused") })
	discard = slog.New(slog.DiscardHandler)
)

func serve(h http.Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	return rec
}

func TestHandlerAllOK(t *testing.T) {
	rec := serve(Handler(discard, map[string]Pinger{"database": ok, "storage": ok, "broker": ok}, Timeout))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"ok","components":{"database":"ok","storage":"ok","broker":"ok"}}`, rec.Body.String())
}

func TestHandlerDegraded(t *testing.T) {
	rec := serve(Handler(discard, map[string]Pinger{"database": ok, "storage": failing}, Timeout))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.JSONEq(t, `{"status":"degraded","components":{"database":"ok","storage":"error"}}`, rec.Body.String())
}

func TestHandlerTimeout(t *testing.T) {
	slow := pingFunc(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	rec := serve(Handler(discard, map[string]Pinger{"broker": slow}, time.Nanosecond))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.JSONEq(t, `{"status":"degraded","components":{"broker":"error"}}`, rec.Body.String())
}

func TestLiveIgnoresDependencies(t *testing.T) {
	rec := serve(Live())
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"ok"}`, rec.Body.String())
}

func TestReady(t *testing.T) {
	var stopping atomic.Bool
	checks := map[string]Pinger{"database": ok}

	rec := serve(Ready(discard, checks, Timeout, &stopping))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"ok","components":{"database":"ok"}}`, rec.Body.String())

	stopping.Store(true)
	rec = serve(Ready(discard, checks, Timeout, &stopping))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.JSONEq(t, `{"status":"stopping"}`, rec.Body.String())
}

func TestReadyWhenShutdownStartsDuringProbe(t *testing.T) {
	var stopping atomic.Bool
	checks := map[string]Pinger{"database": pingFunc(func(context.Context) error {
		stopping.Store(true)
		return nil
	})}

	rec := serve(Ready(discard, checks, Timeout, &stopping))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.JSONEq(t, `{"status":"stopping"}`, rec.Body.String())
}

func TestReadyDegraded(t *testing.T) {
	rec := serve(Ready(discard, map[string]Pinger{"storage": failing}, Timeout, nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.JSONEq(t, `{"status":"degraded","components":{"storage":"error"}}`, rec.Body.String())
}
