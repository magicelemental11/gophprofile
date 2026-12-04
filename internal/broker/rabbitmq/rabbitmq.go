// Package rabbitmq publishes and consumes avatar events through RabbitMQ.
package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sync"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/magicelemental11/gophprofile/internal/domain"
	"github.com/magicelemental11/gophprofile/internal/telemetry"
)

// Exchanges and queues declared by Dial; failed messages end up in QueueDead.
const (
	Exchange        = "avatars.exchange"
	DeadLetter      = "avatars.dlx"
	QueueProcessing = "avatars.processing"
	QueueDeletion   = "avatars.deletion"
	QueueDead       = "avatars.dlq"
)

const (
	confirmTimeout = 5 * time.Second
	drainTimeout   = 20 * time.Second
)

// Message is a delivered event; ID is the message id set by Publish and used for deduplication.
type Message struct {
	ID         string
	RoutingKey string
	Body       []byte
}

// Handler processes one message; an error sends it to the dead-letter queue, except an error
// wrapping context.Canceled after ctx is done, which puts the message back to the queue.
type Handler func(ctx context.Context, m Message) error

// Broker holds one connection and a confirming publishing channel.
type Broker struct {
	conn   *amqp.Connection
	socket net.Conn
	mu     sync.Mutex
	pub    *amqp.Channel
}

// Dial connects to RabbitMQ and declares the topology.
func Dial(addr string) (*Broker, error) {
	return dial(context.Background(), addr)
}

func dial(ctx context.Context, addr string) (*Broker, error) {
	ctx, cancel := context.WithTimeout(ctx, confirmTimeout)
	defer cancel()
	var cleanup func()
	var socket net.Conn
	ready := false
	defer func() {
		if cleanup != nil {
			cleanup()
		}
	}()
	conn, err := amqp.DialConfig(addr, amqp.Config{Dial: func(network, endpoint string) (net.Conn, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, network, endpoint)
		if err != nil {
			return nil, err
		}
		socket = conn
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		cleanup = func() {
			stop()
			if !ready {
				_ = socket.Close()
			}
		}
		return socket, nil
	}})
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return nil, fmt.Errorf("connect: invalid URL: %w", urlErr.Err)
		}
		return nil, fmt.Errorf("connect: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("open channel: %w", err)
	}
	if err := declareTopology(ch); err != nil {
		return nil, err
	}
	if err := ch.Confirm(false); err != nil {
		return nil, fmt.Errorf("enable confirms: %w", err)
	}
	ready = true
	return &Broker{conn: conn, socket: socket, pub: ch}, nil
}

func declareTopology(ch *amqp.Channel) error {
	if err := ch.ExchangeDeclare(Exchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare exchange: %w", err)
	}
	if err := ch.ExchangeDeclare(DeadLetter, amqp.ExchangeFanout, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare dead-letter exchange: %w", err)
	}
	if _, err := ch.QueueDeclare(QueueDead, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare %s: %w", QueueDead, err)
	}
	if err := ch.QueueBind(QueueDead, "", DeadLetter, false, nil); err != nil {
		return fmt.Errorf("bind %s: %w", QueueDead, err)
	}
	bindings := map[string][]string{
		QueueProcessing: {domain.RoutingUploaded, domain.RoutingProcess},
		QueueDeletion:   {domain.RoutingDeleted},
	}
	args := amqp.Table{"x-dead-letter-exchange": DeadLetter}
	for queue, keys := range bindings {
		if _, err := ch.QueueDeclare(queue, true, false, false, false, args); err != nil {
			return fmt.Errorf("declare %s: %w", queue, err)
		}
		for _, key := range keys {
			if err := ch.QueueBind(queue, key, Exchange, false, nil); err != nil {
				return fmt.Errorf("bind %s to %s: %w", queue, key, err)
			}
		}
	}
	return nil
}

// Close closes the connection together with all channels and consumers on it.
func (b *Broker) Close() error {
	return b.conn.CloseDeadline(time.Now().Add(confirmTimeout))
}

func (b *Broker) abort() {
	_ = b.socket.Close()
}

// Ping reports whether the connection is alive.
func (b *Broker) Ping(context.Context) error {
	if b.conn.IsClosed() {
		return errors.New("connection closed")
	}
	return nil
}

// NotifyClose returns a channel that receives an error when the connection drops.
func (b *Broker) NotifyClose() <-chan *amqp.Error {
	return b.conn.NotifyClose(make(chan *amqp.Error, 1))
}

// Publish sends ev as a persistent JSON message with ev.ID as the message id and waits for the broker confirm.
// The trace context of ctx travels in the message headers.
func (b *Broker) Publish(ctx context.Context, ev domain.Event) error {
	ctx, span := otel.Tracer(tracerName).Start(ctx, "publish "+Exchange,
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(append(messageAttrs(ev.ID, ev.RoutingKey),
			semconv.MessagingDestinationName(Exchange),
			semconv.MessagingOperationTypeSend,
		)...))
	err := b.publish(ctx, ev)
	telemetry.End(span, err, nil)
	return err
}

func (b *Broker) publish(ctx context.Context, ev domain.Event) error {
	routingKey := ev.RoutingKey
	headers := amqp.Table{}
	otel.GetTextMapPropagator().Inject(ctx, headerCarrier(headers))
	msg := amqp.Publishing{
		Headers:      headers,
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		MessageId:    ev.ID,
		Timestamp:    time.Now(),
		Body:         ev.Payload,
	}

	ctx, cancel := context.WithTimeout(ctx, confirmTimeout)
	defer cancel()
	dc, err := b.send(ctx, routingKey, msg)
	if err != nil {
		return fmt.Errorf("publish %s: %w", routingKey, err)
	}
	acked, err := dc.WaitContext(ctx)
	if err != nil {
		return fmt.Errorf("confirm %s: %w", routingKey, err)
	}
	if !acked {
		return fmt.Errorf("publish %s: broker rejected the message", routingKey)
	}
	return nil
}

func (b *Broker) send(ctx context.Context, key string, msg amqp.Publishing) (*amqp.DeferredConfirmation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		b.abort()
		close(closed)
	})
	dc, err := b.pub.PublishWithDeferredConfirmWithContext(ctx, Exchange, key, false, false, msg)
	if !stop() {
		<-closed
		return nil, ctx.Err()
	}
	return dc, err
}

// Consume handles messages from queue with up to prefetch concurrent handlers until ctx is done.
// Handled messages are acked, failed ones are rejected to the dead-letter queue. When ctx is
// canceled the consumer stops taking messages and the handlers, whose ctx is canceled too, get
// a bounded time to finish; unacked messages return to the queue. Each message is handled in a
// span continuing the trace from its headers.
func (b *Broker) Consume(ctx context.Context, queue string, prefetch int, h Handler) error {
	ch, err := b.conn.Channel()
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
	tag := queue + "-" + uuid.NewString()
	deliveries, err := ch.Consume(queue, tag, false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume %s: %w", queue, err)
	}

	var wg sync.WaitGroup
	for range prefetch {
		wg.Go(func() {
			for d := range deliveries {
				if ctx.Err() != nil {
					return
				}
				handle(ctx, queue, d, h)
			}
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		if ctx.Err() == nil {
			return fmt.Errorf("consume %s: delivery channel closed", queue)
		}
	case <-ctx.Done():
	}

	closeChannel = false
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = ch.Cancel(tag, false)
		<-done
		_ = ch.Close()
	}()
	timer := time.NewTimer(drainTimeout)
	defer timer.Stop()
	select {
	case <-closed:
		return nil
	case <-timer.C:
		return fmt.Errorf("consume %s: shutdown exceeded %s", queue, drainTimeout)
	}
}

func handle(ctx context.Context, queue string, d amqp.Delivery, h Handler) {
	ctx = otel.GetTextMapPropagator().Extract(ctx, headerCarrier(d.Headers))
	ctx, span := otel.Tracer(tracerName).Start(ctx, "process "+queue,
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(append(messageAttrs(d.MessageId, d.RoutingKey),
			semconv.MessagingDestinationName(queue),
			semconv.MessagingOperationTypeProcess,
		)...))
	err := h(ctx, Message{ID: d.MessageId, RoutingKey: d.RoutingKey, Body: d.Body})
	switch {
	case err == nil:
		_ = d.Ack(false)
	case ctx.Err() != nil && errors.Is(err, context.Canceled):
		span.SetAttributes(attribute.Bool("messaging.rabbitmq.requeued", true))
		_ = d.Nack(false, true)
	default:
		span.SetAttributes(attribute.Bool("messaging.rabbitmq.dead_lettered", true))
		_ = d.Nack(false, false)
	}
	telemetry.End(span, err, nil)
}

const tracerName = "github.com/magicelemental11/gophprofile/internal/broker/rabbitmq"

func messageAttrs(id, routingKey string) []attribute.KeyValue {
	return []attribute.KeyValue{
		semconv.MessagingSystemRabbitMQ,
		semconv.MessagingMessageID(id),
		semconv.MessagingRabbitMQDestinationRoutingKey(routingKey),
	}
}

type headerCarrier amqp.Table

func (c headerCarrier) Get(key string) string {
	v, _ := c[key].(string)
	return v
}

func (c headerCarrier) Set(key, value string) { c[key] = value }

func (c headerCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}
