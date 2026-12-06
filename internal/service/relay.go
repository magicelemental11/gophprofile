package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/magicelemental11/gophprofile/internal/breaker"
	"github.com/magicelemental11/gophprofile/internal/domain"
)

const relayBatch = 100

// Relay publishes events queued in the outbox. Delivery is at least once: the worker
// deduplicates messages by id. Publishing goes through a circuit breaker: while it is open
// events wait in the outbox and the relay does not try to send them.
type Relay struct {
	repo     OutboxRepository
	pub      EventPublisher
	breaker  *breaker.Breaker
	log      *slog.Logger
	interval time.Duration
}

// NewRelay returns a relay that checks the outbox every interval; br may be nil.
func NewRelay(repo OutboxRepository, pub EventPublisher, br *breaker.Breaker, log *slog.Logger, interval time.Duration) *Relay {
	return &Relay{repo: repo, pub: pub, breaker: br, log: log, interval: interval}
}

// Run publishes queued events until ctx is done. Failed events stay queued for the next round.
func (r *Relay) Run(ctx context.Context) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		r.drain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (r *Relay) drain(ctx context.Context) {
	for ctx.Err() == nil {
		n, err := r.repo.PublishPending(ctx, relayBatch, r.publish)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, domain.ErrUnavailable) {
				r.log.WarnContext(ctx, "publish outbox events", slog.Int("published", n), slog.Any("error", err))
			}
			return
		}
		if n < relayBatch {
			return
		}
	}
}

func (r *Relay) publish(ctx context.Context, ev domain.Event) error {
	return r.breaker.Do(func() error { return r.pub.Publish(ctx, ev) })
}
