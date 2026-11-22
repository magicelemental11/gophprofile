package s3

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/magicelemental11/gophprofile/internal/breaker"
	"github.com/magicelemental11/gophprofile/internal/config"
	"github.com/magicelemental11/gophprofile/internal/domain"
	"github.com/magicelemental11/gophprofile/internal/telemetry/telemetrytest"
)

type fake struct {
	srv     *httptest.Server
	down    atomic.Bool
	objects atomic.Int64
}

func fakeS3(t *testing.T) *fake {
	t.Helper()
	f := &fake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bucketOnly := strings.Trim(r.URL.Path, "/") == "avatars"
		if !bucketOnly {
			f.objects.Add(1)
		}
		switch {
		case f.down.Load() && !bucketOnly:
			w.WriteHeader(http.StatusNotImplemented)
		case r.URL.Query().Has("location"):
			_, _ = w.Write([]byte(`<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`))
		case r.Method == http.MethodHead && bucketOnly:
		case r.Method == http.MethodPut:
			w.Header().Set("ETag", `"abc"`)
		default:
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>`))
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) storage(t *testing.T, br *breaker.Breaker) *Storage {
	t.Helper()
	s, err := New(context.Background(), config.S3{
		Endpoint:  strings.TrimPrefix(f.srv.URL, "http://"),
		AccessKey: "k",
		SecretKey: "s",
		Bucket:    "avatars",
	}, br)
	require.NoError(t, err)
	return s
}

func newFake(t *testing.T) *Storage {
	t.Helper()
	return fakeS3(t).storage(t, nil)
}

func newBreaker() *breaker.Breaker {
	return breaker.New("s3", breaker.Settings{Logger: slog.New(slog.DiscardHandler)})
}

func TestBreakerOpensWhenStorageFails(t *testing.T) {
	f := fakeS3(t)
	br := newBreaker()
	s := f.storage(t, br)
	ctx := context.Background()
	f.down.Store(true)

	for range 5 {
		_, err := s.Put(ctx, "originals/a.png", bytes.NewReader([]byte("img")), 3, "image/png")
		require.Error(t, err)
		require.NotErrorIs(t, err, domain.ErrUnavailable)
	}
	require.Equal(t, breaker.StateOpen, br.State())
	sent := f.objects.Load()

	_, err := s.Put(ctx, "originals/a.png", bytes.NewReader([]byte("img")), 3, "image/png")
	require.ErrorIs(t, err, domain.ErrUnavailable)
	_, err = s.Get(ctx, "originals/a.png")
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.ErrorIs(t, s.Delete(ctx, []string{"originals/a.png"}), domain.ErrUnavailable)
	assert.Equal(t, sent, f.objects.Load(), "an open breaker must not reach the storage")

	assert.NoError(t, s.Ping(ctx), "ping bypasses the breaker")
}

func TestMissingObjectsDoNotOpenBreaker(t *testing.T) {
	f := fakeS3(t)
	br := newBreaker()
	s := f.storage(t, br)

	for range 10 {
		_, err := s.Get(context.Background(), "originals/none.png")
		require.ErrorIs(t, err, domain.ErrNotFound)
	}
	_, err := s.Get(context.Background(), "")
	require.ErrorIs(t, err, domain.ErrInvalidParam)
	assert.Equal(t, breaker.StateClosed, br.State())
}

func TestPutSpan(t *testing.T) {
	s := newFake(t)
	rec := telemetrytest.Record(t)
	ctx, parent := otel.Tracer("test").Start(context.Background(), "upload_avatar")

	etag, err := s.Put(ctx, "originals/a.png", bytes.NewReader([]byte("img")), 3, "image/png")
	parent.End()

	require.NoError(t, err)
	assert.Equal(t, "abc", etag)
	put := telemetrytest.Ended(t, rec, "s3.put_object")
	assert.Equal(t, parent.SpanContext().SpanID(), put.Parent().SpanID())
	attrs := telemetrytest.Attrs(put)
	assert.Equal(t, "avatars", attrs["aws.s3.bucket"].AsString())
	assert.Equal(t, "originals/a.png", attrs["aws.s3.key"].AsString())
	assert.Equal(t, int64(3), attrs["file_size"].AsInt64())

	httpSpan := telemetrytest.Ended(t, rec, "HTTP PUT")
	assert.Equal(t, trace.SpanKindClient, httpSpan.SpanKind())
	assert.Equal(t, put.SpanContext().SpanID(), httpSpan.Parent().SpanID())
}

func TestGetMissingIsNotSpanError(t *testing.T) {
	s := newFake(t)
	rec := telemetrytest.Record(t)
	ctx, parent := otel.Tracer("test").Start(context.Background(), "read")

	_, err := s.Get(ctx, "originals/none.png")
	parent.End()

	require.ErrorIs(t, err, domain.ErrNotFound)
	get := telemetrytest.Ended(t, rec, "s3.get_object")
	assert.Equal(t, codes.Unset, get.Status().Code)
}

func TestNoSpansWithoutParent(t *testing.T) {
	s := newFake(t)
	rec := telemetrytest.Record(t)

	require.NoError(t, s.Ping(context.Background()))

	assert.Empty(t, rec.Ended())
}
