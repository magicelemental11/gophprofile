//go:build integration

package rabbitmq

import (
	"context"
	"io"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/magicelemental11/gophprofile/internal/domain"
)

func TestPublishInterruptsBlockedSocketWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
		wait   time.Duration
		want   error
	}{
		{name: "on cancellation", cancel: true, wait: time.Second, want: context.Canceled},
		{name: "on publish deadline", wait: 6 * time.Second, want: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, stall, writing := stallingAMQPProxy(t)
			b, err := Dial(addr)
			require.NoError(t, err)
			t.Cleanup(b.abort)
			stall()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- b.Publish(ctx, domain.Event{ID: "stalled", RoutingKey: domain.RoutingUploaded, Payload: make([]byte, 16<<20)})
			}()

			select {
			case <-writing:
			case <-time.After(2 * time.Second):
				t.Fatal("publish did not reach the socket")
			}
			if tc.cancel {
				cancel()
			}
			select {
			case err := <-done:
				require.ErrorIs(t, err, tc.want)
			case <-time.After(tc.wait):
				t.Fatal("publish remained blocked")
			}
		})
	}
}

func stallingAMQPProxy(t *testing.T) (string, func(), <-chan struct{}) {
	t.Helper()
	target, err := url.Parse(testURL)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	stall, writing, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
	})
	go func() {
		client, err := ln.Accept()
		if err != nil {
			return
		}
		defer client.Close()
		upstream, err := net.DialTimeout("tcp", target.Host, time.Second)
		if err != nil {
			return
		}
		defer upstream.Close()
		go func() { _, _ = io.Copy(client, upstream) }()

		buf := make([]byte, 32<<10)
		for {
			n, err := client.Read(buf)
			if err != nil {
				return
			}
			select {
			case <-stall:
				close(writing)
				<-done
				return
			default:
			}
			if _, err := upstream.Write(buf[:n]); err != nil {
				return
			}
		}
	}()
	proxy := *target
	proxy.Host = ln.Addr().String()
	return proxy.String(), func() { close(stall) }, writing
}
