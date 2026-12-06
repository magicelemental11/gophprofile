//go:build integration

package rabbitmq

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"

	"github.com/magicelemental11/gophprofile/internal/health"
)

func TestConsumerReadiness(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target int
		cancel bool
	}{
		{name: "losing processing consumer", target: 0},
		{name: "losing deletion consumer", target: 1},
		{name: "stopping worker", target: 0, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := Dial(testURL)
			require.NoError(t, err)
			defer b.Close()
			admin, err := b.conn.Channel()
			require.NoError(t, err)
			defer admin.Close()
			type runningConsumer struct {
				queue string
				*Consumer
				done chan error
			}
			var consumers [2]runningConsumer
			for i, prefix := range []string{QueueProcessing, QueueDeletion} {
				queue := prefix + "-" + uuid.NewString()
				_, err := admin.QueueDeclare(queue, false, false, true, false, nil)
				require.NoError(t, err)
				consumers[i] = runningConsumer{queue: queue, Consumer: b.Consumer(queue), done: make(chan error, 1)}
			}
			target, peer := consumers[tc.target], consumers[1-tc.target]

			checks := map[string]health.Pinger{"broker": b, QueueProcessing: consumers[0], QueueDeletion: consumers[1]}
			ready := health.Ready(slog.New(slog.DiscardHandler), checks, health.Timeout, nil)
			status := func(probe string, h http.Handler) int {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, probe, nil))
				return rec.Code
			}
			require.Equal(t, http.StatusServiceUnavailable, status("/readyz", ready), "connected broker is not sufficient")
			require.Equal(t, http.StatusOK, status("/livez", health.Live()))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			busy, release := make(chan struct{}), make(chan struct{})
			finish := sync.OnceFunc(func() { close(release) })
			defer finish()
			for i, c := range consumers {
				go func() {
					c.done <- c.Run(ctx, 1, func(ctx context.Context, _ Message) error {
						if c.queue == target.queue {
							close(busy)
							<-release
						}
						return ctx.Err()
					})
				}()
				require.Eventually(t, func() bool { return c.Ping(ctx) == nil }, 2*time.Second, 5*time.Millisecond)
				if i == 0 {
					require.Equal(t, http.StatusServiceUnavailable, status("/readyz", ready), "only one consumer registered")
				}
			}
			require.Equal(t, http.StatusOK, status("/readyz", ready))

			require.NoError(t, admin.PublishWithContext(ctx, "", target.queue, false, false, amqp.Publishing{Body: []byte("event")}))
			select {
			case <-busy:
			case <-time.After(2 * time.Second):
				t.Fatal("target consumer did not get a message")
			}
			if tc.cancel {
				cancel()
				require.Equal(t, http.StatusServiceUnavailable, status("/readyz", ready))
			} else {
				_, err := admin.QueueDelete(target.queue, false, false, false)
				require.NoError(t, err)
				require.Eventually(t, func() bool {
					return status("/readyz", ready) == http.StatusServiceUnavailable
				}, 2*time.Second, 5*time.Millisecond, "consumer loss is visible before in-flight work returns")
				require.NoError(t, peer.Ping(ctx))
			}
			require.NoError(t, b.Ping(t.Context()))
			require.Equal(t, http.StatusOK, status("/livez", health.Live()))

			finish()
			select {
			case err := <-target.done:
				if tc.cancel {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, target.queue)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("inactive consumer did not stop")
			}
			cancel()
			select {
			case err := <-peer.done:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("remaining consumer did not stop")
			}
			require.NoError(t, b.Close())
			require.Error(t, b.Ping(t.Context()))
			require.Equal(t, http.StatusOK, status("/livez", health.Live()))
		})
	}
}
