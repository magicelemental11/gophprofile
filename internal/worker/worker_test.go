package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"github.com/magicelemental11/gophprofile/internal/domain"
	"github.com/magicelemental11/gophprofile/internal/service"
	"github.com/magicelemental11/gophprofile/internal/telemetry/telemetrytest"
)

var errTemporary = errors.New("s3 unavailable")

type fakeProcessor struct {
	errs    []error
	calls   int
	got     []domain.AvatarProcessEvent
	deleted []domain.AvatarDeleteEvent
	failed  []string
	msgIDs  []string
	failErr error
	onCall  func(ctx context.Context)
}

func (f *fakeProcessor) Process(ctx context.Context, messageID string, ev domain.AvatarProcessEvent) error {
	if f.onCall != nil {
		f.onCall(ctx)
	}
	f.calls++
	f.got = append(f.got, ev)
	f.msgIDs = append(f.msgIDs, messageID)
	return f.next()
}

func (f *fakeProcessor) DeleteFiles(_ context.Context, messageID string, ev domain.AvatarDeleteEvent) error {
	f.calls++
	f.deleted = append(f.deleted, ev)
	f.msgIDs = append(f.msgIDs, messageID)
	return f.next()
}

func (f *fakeProcessor) next() error {
	if len(f.errs) == 0 {
		return nil
	}
	err := f.errs[0]
	f.errs = f.errs[1:]
	return err
}

func (f *fakeProcessor) MarkFailed(_ context.Context, avatarID string) error {
	f.failed = append(f.failed, avatarID)
	return f.failErr
}

type recordedSleeps struct {
	delays []time.Duration
}

func (r *recordedSleeps) sleep(ctx context.Context, d time.Duration) error {
	r.delays = append(r.delays, d)
	return ctx.Err()
}

type observed struct {
	operation string
	outcome   domain.Outcome
}

type fakeMetrics struct {
	messages     []observed
	retried      []string
	deadLettered []string
}

func (m *fakeMetrics) ObserveMessage(_ context.Context, operation string, o domain.Outcome, _ time.Duration) {
	m.messages = append(m.messages, observed{operation, o})
}
func (m *fakeMetrics) Retried(operation string) { m.retried = append(m.retried, operation) }
func (m *fakeMetrics) DeadLettered(operation string) {
	m.deadLettered = append(m.deadLettered, operation)
}

func newTestWorker(p *fakeProcessor, maxRetries int) (*Worker, *recordedSleeps) {
	w, s, _ := newObservedWorker(p, maxRetries)
	return w, s
}

func newObservedWorker(p *fakeProcessor, maxRetries int) (*Worker, *recordedSleeps, *fakeMetrics) {
	m := &fakeMetrics{}
	w := New(p, m, slog.New(slog.DiscardHandler), maxRetries)
	s := &recordedSleeps{}
	w.sleep = s.sleep
	return w, s, m
}

func body(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func TestHandleUploaded(t *testing.T) {
	p := &fakeProcessor{}
	w, sleeps := newTestWorker(p, 5)

	err := w.Handle(context.Background(), Message{
		ID: "m1", RoutingKey: domain.RoutingUploaded,
		Body: body(t, domain.AvatarUploadEvent{AvatarID: "a1", UserID: "u", S3Key: "k"}),
	})
	require.NoError(t, err)
	require.Len(t, p.got, 1)
	assert.Equal(t, domain.AvatarProcessEvent{AvatarID: "a1", Operations: domain.DefaultOperations()}, p.got[0])
	assert.Equal(t, []string{"m1"}, p.msgIDs)
	assert.Empty(t, sleeps.delays)
}

func TestHandleProcess(t *testing.T) {
	p := &fakeProcessor{}
	w, _ := newTestWorker(p, 5)
	ev := domain.AvatarProcessEvent{AvatarID: "a1", Operations: []domain.ProcessingOp{{Type: domain.OpResize, Size: domain.Size300}}}

	require.NoError(t, w.Handle(context.Background(), Message{ID: "m", RoutingKey: domain.RoutingProcess, Body: body(t, ev)}))
	assert.Equal(t, []domain.AvatarProcessEvent{ev}, p.got)
}

func TestHandleDeleted(t *testing.T) {
	p := &fakeProcessor{errs: []error{errTemporary, nil}}
	w, sleeps := newTestWorker(p, 5)
	ev := domain.AvatarDeleteEvent{AvatarID: "a1", S3Keys: []string{"originals/a1.png", "thumbnails/a1/100x100.jpg"}}

	require.NoError(t, w.Handle(context.Background(), Message{ID: "m", RoutingKey: domain.RoutingDeleted, Body: body(t, ev)}))
	assert.Equal(t, []domain.AvatarDeleteEvent{ev, ev}, p.deleted)
	assert.Equal(t, []string{"m", "m"}, p.msgIDs)
	assert.Equal(t, []time.Duration{500 * time.Millisecond}, sleeps.delays)
	assert.Empty(t, p.got)
}

func TestHandleDeletedGivesUpWithoutMarkFailed(t *testing.T) {
	p := &fakeProcessor{errs: []error{errTemporary, errTemporary}}
	w, _ := newTestWorker(p, 2)

	err := w.Handle(context.Background(), Message{ID: "m", RoutingKey: domain.RoutingDeleted, Body: body(t, domain.AvatarDeleteEvent{AvatarID: "a1"})})
	require.ErrorIs(t, err, errTemporary)
	assert.Equal(t, 2, p.calls)
	assert.Empty(t, p.failed)
}

func TestHandleRetriesWithBackoff(t *testing.T) {
	p := &fakeProcessor{errs: []error{errTemporary, errTemporary, nil}}
	w, sleeps := newTestWorker(p, 5)

	err := w.Handle(context.Background(), Message{ID: "m", RoutingKey: domain.RoutingUploaded, Body: body(t, domain.AvatarUploadEvent{AvatarID: "a1"})})
	require.NoError(t, err)
	assert.Equal(t, 3, p.calls)
	assert.Equal(t, []time.Duration{500 * time.Millisecond, time.Second}, sleeps.delays)
	assert.Empty(t, p.failed)
}

func TestHandleGivesUp(t *testing.T) {
	p := &fakeProcessor{errs: []error{errTemporary, errTemporary, errTemporary, errTemporary}}
	w, sleeps := newTestWorker(p, 4)

	err := w.Handle(context.Background(), Message{ID: "m", RoutingKey: domain.RoutingUploaded, Body: body(t, domain.AvatarUploadEvent{AvatarID: "a1"})})
	require.ErrorIs(t, err, errTemporary)
	assert.Equal(t, 4, p.calls)
	assert.Equal(t, []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}, sleeps.delays)
	assert.Equal(t, []string{"a1"}, p.failed)
}

func TestHandlePermanentNotRetried(t *testing.T) {
	p := &fakeProcessor{errs: []error{fmt.Errorf("%w: corrupted", service.ErrPermanent)}}
	w, sleeps := newTestWorker(p, 5)

	err := w.Handle(context.Background(), Message{ID: "m", RoutingKey: domain.RoutingUploaded, Body: body(t, domain.AvatarUploadEvent{AvatarID: "a1"})})
	require.ErrorIs(t, err, service.ErrPermanent)
	assert.Equal(t, 1, p.calls)
	assert.Empty(t, sleeps.delays)
	assert.Equal(t, []string{"a1"}, p.failed)
}

func TestHandleBadMessages(t *testing.T) {
	p := &fakeProcessor{}
	w, _ := newTestWorker(p, 5)

	assert.ErrorIs(t, w.Handle(context.Background(), Message{RoutingKey: domain.RoutingUploaded, Body: []byte("{")}), service.ErrPermanent)
	assert.ErrorIs(t, w.Handle(context.Background(), Message{RoutingKey: domain.RoutingProcess, Body: []byte("[]")}), service.ErrPermanent)
	assert.ErrorIs(t, w.Handle(context.Background(), Message{RoutingKey: domain.RoutingDeleted, Body: []byte("{")}), service.ErrPermanent)
	assert.ErrorIs(t, w.Handle(context.Background(), Message{RoutingKey: "avatar.unknown", Body: []byte("{}")}), service.ErrPermanent)
	assert.Zero(t, p.calls)
}

func TestHandleCanceledBeforeStart(t *testing.T) {
	p := &fakeProcessor{}
	w, _, m := newObservedWorker(p, 5)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := w.Handle(ctx, Message{ID: "m", RoutingKey: domain.RoutingUploaded, Body: body(t, domain.AvatarUploadEvent{AvatarID: "a1"})})
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, p.calls)
	assert.Empty(t, p.failed)
	assert.Empty(t, m.messages)
	assert.Empty(t, m.deadLettered)
}

func TestHandleCancelFinishesAttemptAndSkipsRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var attemptErr error
	p := &fakeProcessor{errs: []error{errTemporary}, onCall: func(attemptCtx context.Context) {
		cancel()
		attemptErr = attemptCtx.Err()
	}}
	w, _, m := newObservedWorker(p, 5)
	w.sleep = sleepContext

	start := time.Now()
	err := w.Handle(ctx, Message{ID: "m", RoutingKey: domain.RoutingUploaded, Body: body(t, domain.AvatarUploadEvent{AvatarID: "a1"})})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, errTemporary)
	assert.Less(t, time.Since(start), baseDelay)
	assert.NoError(t, attemptErr, "attempt in progress is not canceled")
	assert.Equal(t, 1, p.calls)
	assert.Empty(t, p.failed, "interrupted message is not marked failed")
	assert.Empty(t, m.messages)
	assert.Empty(t, m.deadLettered)
}

func TestHandleFailedAfterCancelIsNotInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &fakeProcessor{errs: []error{fmt.Errorf("%w: corrupted", service.ErrPermanent)}, onCall: func(context.Context) { cancel() }}
	w, _, m := newObservedWorker(p, 5)

	err := w.Handle(ctx, Message{ID: "m", RoutingKey: domain.RoutingUploaded, Body: body(t, domain.AvatarUploadEvent{AvatarID: "a1"})})
	require.ErrorIs(t, err, service.ErrPermanent)
	assert.NotErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{"a1"}, p.failed)
	assert.Equal(t, []string{operationProcess}, m.deadLettered)
}

func TestBackoffCap(t *testing.T) {
	assert.Equal(t, 500*time.Millisecond, backoff(0))
	assert.Equal(t, 4*time.Second, backoff(3))
	assert.Equal(t, maxDelay, backoff(20))
}

func TestSleepContext(t *testing.T) {
	assert.NoError(t, sleepContext(context.Background(), time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, sleepContext(ctx, time.Hour), context.Canceled)
}

func TestRetriesAreSpanEvents(t *testing.T) {
	rec := telemetrytest.Record(t)
	p := &fakeProcessor{errs: []error{errTemporary, errTemporary, nil}}
	w, _ := newTestWorker(p, 5)
	ctx, span := otel.Tracer("test").Start(context.Background(), "process avatars.deletion")

	err := w.Handle(ctx, Message{ID: "m", RoutingKey: domain.RoutingDeleted, Body: body(t, domain.AvatarDeleteEvent{AvatarID: "a1"})})
	span.End()

	require.NoError(t, err)
	events := telemetrytest.Ended(t, rec, "process avatars.deletion").Events()
	require.Len(t, events, 2)
	assert.Equal(t, "retry", events[0].Name)
	assert.Contains(t, events[0].Attributes, attribute.Int("attempt", 1))
	assert.Contains(t, events[1].Attributes, attribute.String("error", errTemporary.Error()))
}

func TestHandleMetrics(t *testing.T) {
	p := &fakeProcessor{errs: []error{errTemporary, nil, errTemporary, errTemporary}}
	w, _, m := newObservedWorker(p, 2)
	ctx := context.Background()

	require.NoError(t, w.Handle(ctx, Message{ID: "m1", RoutingKey: domain.RoutingDeleted, Body: body(t, domain.AvatarDeleteEvent{AvatarID: "a1"})}))
	require.Error(t, w.Handle(ctx, Message{ID: "m2", RoutingKey: domain.RoutingUploaded, Body: body(t, domain.AvatarUploadEvent{AvatarID: "a2"})}))
	require.Error(t, w.Handle(ctx, Message{ID: "m3", RoutingKey: domain.RoutingDeleted, Body: []byte("{")}))

	assert.Equal(t, []observed{
		{operationDelete, domain.OutcomeSuccess},
		{operationProcess, domain.OutcomeError},
		{operationDelete, domain.OutcomeError},
	}, m.messages)
	assert.Equal(t, []string{operationDelete, operationProcess}, m.retried)
	assert.Equal(t, []string{operationProcess, operationDelete}, m.deadLettered)
}

func TestHandleDuplicateIsSkipped(t *testing.T) {
	p := &fakeProcessor{errs: []error{service.ErrDuplicate}}
	w, sleeps, m := newObservedWorker(p, 5)

	require.NoError(t, w.Handle(context.Background(), Message{ID: "m1", RoutingKey: domain.RoutingUploaded, Body: body(t, domain.AvatarUploadEvent{AvatarID: "a1"})}))
	assert.Equal(t, 1, p.calls, "not retried")
	assert.Empty(t, sleeps.delays)
	assert.Empty(t, p.failed)
	assert.Empty(t, m.deadLettered)
	assert.Equal(t, []observed{{operationProcess, domain.OutcomeSkipped}}, m.messages)
}
