package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/magicelemental11/gophprofile/internal/config"
	"github.com/magicelemental11/gophprofile/internal/domain"
	"github.com/magicelemental11/gophprofile/internal/handlers"
)

type slowUploader struct {
	handlers.AvatarService
	started  chan struct{}
	cleaning chan struct{}
	cleanup  chan struct{}
}

func (*slowUploader) MaxSize() int64 { return 10 << 20 }

func (u *slowUploader) Upload(_ context.Context, _, _ string, r io.Reader) (domain.Avatar, error) {
	close(u.started)
	body, err := io.ReadAll(r)
	if err != nil {
		close(u.cleaning)
		<-u.cleanup
		return domain.Avatar{}, err
	}
	if string(body) != "image-data" {
		return domain.Avatar{}, errors.New("unexpected image data")
	}
	return domain.Avatar{ID: "a1"}, nil
}

func TestDrainHTTPWithSlowUpload(t *testing.T) {
	for _, tc := range []struct {
		name     string
		finish   bool
		deadline time.Duration
	}{
		{name: "finishes within budget", finish: true, deadline: time.Second},
		{name: "connection closes when budget expires", deadline: 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &slowUploader{started: make(chan struct{}), cleaning: make(chan struct{}), cleanup: make(chan struct{})}
			releaseCleanup := sync.OnceFunc(func() { close(up.cleanup) })
			defer releaseCleanup()
			requests := &activeRequests{handler: handlers.NewRouter(handlers.Deps{Logger: slog.New(slog.DiscardHandler), Avatars: up})}
			srv := newHTTPServer(t.Context(), config.Server{ShutdownTimeout: 5 * time.Second}, requests)
			t.Cleanup(func() { _ = srv.Close() })
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			closed := make(chan struct{})
			srv.RegisterOnShutdown(func() { close(closed) })
			go func() { _ = srv.Serve(listener) }()

			conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
			const prefix = "--upload\r\nContent-Disposition: form-data; name=\"file\"; filename=\"image.png\"\r\n\r\ni"
			const rest = "mage-data\r\n--upload--\r\n"
			_, err = fmt.Fprintf(conn, "POST /api/v1/avatars HTTP/1.1\r\nHost: localhost\r\nX-User-ID: test\r\nContent-Type: multipart/form-data; boundary=upload\r\nContent-Length: %d\r\n\r\n%s", len(prefix)+len(rest), prefix)
			require.NoError(t, err)
			select {
			case <-up.started:
			case <-time.After(time.Second):
				t.Fatal("upload did not reach the server")
			}

			drained := make(chan error, 1)
			go func() { drained <- drainHTTP(t.Context(), srv, tc.deadline) }()
			if tc.finish {
				select {
				case <-closed:
				case <-time.After(time.Second):
					t.Fatal("server did not start draining")
				}
				_, err := io.WriteString(conn, rest)
				require.NoError(t, err)
				res, err := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, err)
				defer res.Body.Close()
				require.Equal(t, http.StatusCreated, res.StatusCode)
				require.NoError(t, <-drained)
				return
			}
			require.ErrorIs(t, <-drained, context.DeadlineExceeded)
			_, err = bufio.NewReader(conn).ReadByte()
			require.ErrorIs(t, err, io.EOF)
			select {
			case <-up.cleaning:
			case <-time.After(time.Second):
				t.Fatal("closing the connection did not interrupt the upload")
			}
			var background sync.WaitGroup
			background.Go(requests.wait)
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			require.ErrorIs(t, waitForBackground(ctx, &background), context.DeadlineExceeded)
			releaseCleanup()
			require.NoError(t, waitForBackground(t.Context(), &background))
		})
	}
}
