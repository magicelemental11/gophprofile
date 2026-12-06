package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/magicelemental11/gophprofile/internal/config"
)

const (
	backgroundTimeout = 5 * time.Second
	flushTimeout      = 5 * time.Second
	headerTimeout     = 5 * time.Second
	ioTimeout         = 2 * time.Minute
	idleTimeout       = 2 * time.Minute
)

func newHTTPServer(ctx context.Context, cfg config.Server, handler http.Handler) *http.Server {
	headers := min(headerTimeout, cfg.ShutdownTimeout/2)
	ioWindow := min(ioTimeout, cfg.ShutdownTimeout-headers)
	return &http.Server{
		Addr:              cfg.Address,
		Handler:           handler,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: headers,
		ReadTimeout:       ioWindow,
		WriteTimeout:      ioWindow,
		IdleTimeout:       idleTimeout,
	}
}

type activeRequests struct {
	handler http.Handler
	mu      sync.Mutex
	closed  bool
	wg      sync.WaitGroup
}

func (a *activeRequests) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	a.wg.Add(1)
	a.mu.Unlock()
	defer a.wg.Done()
	a.handler.ServeHTTP(w, r)
}

func (a *activeRequests) wait() {
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
	a.wg.Wait()
}

func drainHTTP(ctx context.Context, srv *http.Server, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		return errors.Join(fmt.Errorf("drain HTTP: %w", err), srv.Close())
	}
	return nil
}

func waitForBackground(ctx context.Context, background *sync.WaitGroup) error {
	ctx, cancel := context.WithTimeout(ctx, backgroundTimeout)
	defer cancel()
	done := make(chan struct{})
	go func() {
		background.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("stop background services: %w", ctx.Err())
	}
}
