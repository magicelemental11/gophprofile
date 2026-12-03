package rabbitmq

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/magicelemental11/gophprofile/internal/domain"
)

// Publisher sends events over a connection maintained independently of the outbox.
type Publisher struct {
	live atomic.Pointer[Broker]
}

// Maintain connects and restores the publishing channel until ctx is canceled.
// Run it once per Publisher; readiness stays false while RabbitMQ is unavailable.
func (p *Publisher) Maintain(ctx context.Context, addr string, log *slog.Logger) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	defer p.disconnect()
	warned := false
	for ctx.Err() == nil {
		if p.Ping(ctx) != nil {
			p.disconnect()
			b, err := dial(ctx, addr)
			if err == nil {
				p.live.Store(b)
				warned = false
			} else if !warned && ctx.Err() == nil {
				log.WarnContext(ctx, "connect publisher", slog.Any("error", err))
				warned = true
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *Publisher) disconnect() {
	if b := p.live.Swap(nil); b != nil {
		_ = b.Close()
	}
}

// Ping reports whether the publishing channel is available.
func (p *Publisher) Ping(ctx context.Context) error {
	b := p.live.Load()
	if b == nil || b.pub.IsClosed() {
		return amqp.ErrClosed
	}
	return b.Ping(ctx)
}

// Publish forwards an event to the current connection and waits for confirmation.
func (p *Publisher) Publish(ctx context.Context, ev domain.Event) error {
	if b := p.live.Load(); b != nil {
		return b.Publish(ctx, ev)
	}
	return amqp.ErrClosed
}
