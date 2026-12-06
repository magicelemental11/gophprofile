package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

var errConsumerInactive = errors.New("consumer is not active")

// Consumer serves one subscription to a queue.
type Consumer struct {
	broker *Broker
	queue  string
	active atomic.Pointer[subscription]
}

type subscription struct {
	channel *amqp.Channel
	stopped <-chan struct{}
}

// Consumer creates a subscription that starts when Run is called.
func (b *Broker) Consumer(queue string) *Consumer {
	return &Consumer{broker: b, queue: queue}
}

// Ping reports whether the subscription has been registered and can receive messages.
func (c *Consumer) Ping(ctx context.Context) error {
	s := c.active.Load()
	if s == nil || s.channel.IsClosed() {
		return errConsumerInactive
	}
	select {
	case <-s.stopped:
		return errConsumerInactive
	default:
		return c.broker.Ping(ctx)
	}
}

// Run handles messages until ctx is done or the subscription is lost. Call it once at a time.
// One handler runs at a time; prefetch only bounds unacknowledged deliveries.
// Started handlers get a bounded time to finish; unacked messages return to the queue.
func (c *Consumer) Run(ctx context.Context, prefetch int, h Handler) error {
	if ctx.Err() != nil {
		return nil
	}
	ch, err := c.broker.conn.Channel()
	if err != nil {
		return fmt.Errorf("open channel: %w", err)
	}
	closeChannel := true
	defer func() {
		if closeChannel {
			_ = ch.Close()
		}
	}()
	if err := ch.Qos(prefetch, 0, false); err != nil {
		return fmt.Errorf("set qos: %w", err)
	}
	tag := c.queue + "-" + uuid.NewString()
	channelClosed := ch.NotifyClose(make(chan *amqp.Error, 1))
	consumerCanceled := ch.NotifyCancel(make(chan string, 1))
	deliveries, err := ch.Consume(c.queue, tag, false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume %s: %w", c.queue, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.active.Store(&subscription{channel: ch, stopped: ctx.Done()})

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case d, ok := <-deliveries:
				if !ok || ctx.Err() != nil {
					return
				}
				handle(ctx, c.queue, d, h)
			}
		}
	}()

	var runErr error
	select {
	case <-ctx.Done():
	case amqpErr := <-channelClosed:
		runErr = amqp.ErrClosed
		if amqpErr != nil {
			runErr = amqpErr
		}
	case <-consumerCanceled:
		runErr = errors.New("broker canceled consumer")
	case <-done:
		runErr = errors.New("delivery channel closed")
	}
	stopping := ctx.Err() != nil
	c.active.Store(nil)
	cancel()

	closeChannel = false
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		if stopping {
			_ = ch.Cancel(tag, false)
		}
		<-done
		_ = ch.Close()
	}()
	timer := time.NewTimer(drainTimeout)
	defer timer.Stop()
	if stopping {
		runErr = nil
	}
	select {
	case <-closed:
	case <-timer.C:
		runErr = errors.Join(runErr, fmt.Errorf("shutdown exceeded %s", drainTimeout))
	}
	if runErr != nil {
		return fmt.Errorf("consume %s: %w", c.queue, runErr)
	}
	return nil
}
