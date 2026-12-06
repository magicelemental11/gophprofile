// Package health serves the health, liveness and readiness endpoints.
package health

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Timeout bounds the dependency checks of one request.
const Timeout = 2 * time.Second

// Pinger is a dependency whose availability is checked by Handler and Ready.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Response is the body of the health and readiness endpoints.
type Response struct {
	Status     string            `json:"status"`
	Components map[string]string `json:"components,omitempty"`
}

// Handler reports 200 when every dependency answers and 503 otherwise.
func Handler(log *slog.Logger, checks map[string]Pinger, timeout time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status, resp := check(r.Context(), log, checks, timeout)
		writeJSON(w, status, resp)
	}
}

// Live reports that the process is up without looking at its dependencies.
func Live() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, Response{Status: "ok"})
	}
}

// Ready is Handler that also reports 503 once stopping is set; a nil stopping is never set.
func Ready(log *slog.Logger, checks map[string]Pinger, timeout time.Duration, stopping *atomic.Bool) http.HandlerFunc {
	isStopping := func() bool { return stopping != nil && stopping.Load() }
	return func(w http.ResponseWriter, r *http.Request) {
		if !isStopping() {
			status, resp := check(r.Context(), log, checks, timeout)
			if !isStopping() {
				writeJSON(w, status, resp)
				return
			}
		}
		writeJSON(w, http.StatusServiceUnavailable, Response{Status: "stopping"})
	}
}

func check(ctx context.Context, log *slog.Logger, checks map[string]Pinger, timeout time.Duration) (int, Response) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp := Response{Status: "ok", Components: make(map[string]string, len(checks))}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for name, p := range checks {
		wg.Go(func() {
			state := "ok"
			if err := p.Ping(ctx); err != nil {
				log.WarnContext(ctx, "health check failed", slog.String("component", name), slog.Any("error", err))
				state = "error"
			}
			mu.Lock()
			resp.Components[name] = state
			mu.Unlock()
		})
	}
	wg.Wait()

	status := http.StatusOK
	for _, state := range resp.Components {
		if state != "ok" {
			resp.Status = "degraded"
			status = http.StatusServiceUnavailable
		}
	}
	return status, resp
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
