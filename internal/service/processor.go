package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"

	"github.com/magicelemental11/gophprofile/internal/domain"
	"github.com/magicelemental11/gophprofile/internal/imaging"
)

// ErrPermanent marks failures that retrying cannot fix.
var ErrPermanent = errors.New("permanent failure")

// ErrDuplicate means the message was already handled and nothing was done.
var ErrDuplicate = errors.New("message already handled")

// Processor implements the background work: thumbnails and file cleanup.
type Processor struct {
	repo  AvatarRepository
	store ObjectStorage
	log   *slog.Logger
}

// NewProcessor wires the processor to its ports.
func NewProcessor(repo AvatarRepository, store ObjectStorage, log *slog.Logger) *Processor {
	return &Processor{repo: repo, store: store, log: log}
}

// Process generates the requested thumbnails. A repeated message or thumbnails that already
// exist are skipped with ErrDuplicate, and thumbnails of a deleted avatar are removed, so
// redelivery is safe. Errors wrapping ErrPermanent must not be retried.
func (p *Processor) Process(ctx context.Context, messageID string, ev domain.AvatarProcessEvent) error {
	ctx, span := startSpan(ctx, "process_avatar", attribute.String("avatar_id", ev.AvatarID), attribute.String("messaging.message.id", messageID))
	err := p.process(ctx, messageID, ev)
	endMessageSpan(span, err)
	return err
}

func (p *Processor) process(ctx context.Context, messageID string, ev domain.AvatarProcessEvent) error {
	if err := validateIDs(messageID, ev.AvatarID); err != nil {
		return err
	}
	for _, op := range ev.Operations {
		if op.Type != domain.OpResize || !slices.Contains(domain.ThumbnailSizes, op.Size) {
			return fmt.Errorf("%w: unsupported operation %s %s", ErrPermanent, op.Type, op.Size)
		}
	}
	if err := p.skipDuplicate(ctx, messageID); err != nil {
		return err
	}
	a, err := p.repo.Get(ctx, ev.AvatarID)
	if errors.Is(err, domain.ErrNotFound) {
		p.log.InfoContext(ctx, "skip processing of missing avatar", slog.String("avatar_id", ev.AvatarID))
		return p.removeThumbnails(ctx, ev.AvatarID)
	}
	if err != nil {
		return err
	}
	if a.UploadStatus != domain.UploadUploaded {
		return fmt.Errorf("%w: avatar %s is %s", ErrPermanent, a.ID, a.UploadStatus)
	}
	if a.ProcessingStatus == domain.ProcessingCompleted && hasAll(a, ev.Operations) {
		if err := p.repo.MarkProcessed(ctx, messageID); err != nil {
			return err
		}
		return ErrDuplicate
	}

	err = p.repo.SetProcessingStatus(ctx, a.ID, domain.ProcessingProcessing)
	if errors.Is(err, domain.ErrNotFound) {
		p.log.InfoContext(ctx, "avatar deleted before processing", slog.String("avatar_id", a.ID))
		return p.removeThumbnails(ctx, a.ID)
	}
	if err != nil {
		return err
	}
	keys, err := p.thumbnails(ctx, a, ev.Operations)
	if errors.Is(err, domain.ErrNotFound) {
		if _, getErr := p.repo.Get(ctx, a.ID); errors.Is(getErr, domain.ErrNotFound) {
			p.log.InfoContext(ctx, "avatar deleted during processing", slog.String("avatar_id", a.ID))
			return p.removeThumbnails(ctx, a.ID)
		}
	}
	if err != nil {
		return err
	}
	ok, err := p.repo.CompleteProcessing(ctx, a.ID, keys, messageID)
	if err != nil {
		return err
	}
	if !ok {
		p.log.InfoContext(ctx, "avatar deleted during processing", slog.String("avatar_id", a.ID))
		return p.removeThumbnails(ctx, a.ID)
	}
	return nil
}

func (p *Processor) skipDuplicate(ctx context.Context, messageID string) error {
	done, err := p.repo.IsProcessed(ctx, messageID)
	if err != nil {
		return err
	}
	if done {
		return ErrDuplicate
	}
	return nil
}

func (p *Processor) removeThumbnails(ctx context.Context, avatarID string) error {
	if err := p.store.Delete(ctx, domain.ThumbnailKeysOf(avatarID)); err != nil {
		return fmt.Errorf("remove thumbnails: %w", err)
	}
	return nil
}

func validateIDs(messageID, avatarID string) error {
	if uuid.Validate(messageID) != nil {
		return fmt.Errorf("%w: invalid message id %q", ErrPermanent, messageID)
	}
	if uuid.Validate(avatarID) != nil {
		return fmt.Errorf("%w: invalid avatar id %q", ErrPermanent, avatarID)
	}
	return nil
}

func hasAll(a domain.Avatar, ops []domain.ProcessingOp) bool {
	for _, op := range ops {
		if _, ok := a.ThumbnailKeys[op.Size]; !ok {
			return false
		}
	}
	return true
}

func (p *Processor) thumbnails(ctx context.Context, a domain.Avatar, ops []domain.ProcessingOp) (map[domain.Size]string, error) {
	format, ok := domain.FormatFromMIME(a.MimeType)
	if !ok {
		return nil, fmt.Errorf("%w: unsupported type %q", ErrPermanent, a.MimeType)
	}
	body, err := p.store.Get(ctx, a.S3Key)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, fmt.Errorf("%w: original is missing: %w", ErrPermanent, err)
	}
	if err != nil {
		return nil, fmt.Errorf("download original: %w", err)
	}
	img, err := decodeStoredImage(body, format)
	_ = body.Close()
	if errors.Is(err, domain.ErrInvalidFormat) {
		return nil, fmt.Errorf("%w: %w", ErrPermanent, err)
	}
	if err != nil {
		return nil, fmt.Errorf("download original: %w", err)
	}

	keys := make(map[domain.Size]string, len(a.ThumbnailKeys)+len(ops))
	for s, k := range a.ThumbnailKeys {
		keys[s] = k
	}
	for _, op := range ops {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if err := imaging.Encode(&buf, imaging.Thumbnail(img, op.Size), domain.FormatJPEG); err != nil {
			return nil, fmt.Errorf("%w: encode thumbnail: %w", ErrPermanent, err)
		}
		key := domain.ThumbnailKey(a.ID, op.Size)
		if _, err := p.store.Put(ctx, key, &buf, int64(buf.Len()), domain.FormatJPEG.MIME()); err != nil {
			return nil, fmt.Errorf("upload thumbnail: %w", err)
		}
		keys[op.Size] = key
	}
	return keys, nil
}

// DeleteFiles removes the original and all thumbnails of a deleted avatar. Keys that belong
// to another avatar or an avatar that is not deleted make the message permanently invalid.
// A repeated message is skipped with ErrDuplicate.
func (p *Processor) DeleteFiles(ctx context.Context, messageID string, ev domain.AvatarDeleteEvent) error {
	ctx, span := startSpan(ctx, "delete_files",
		attribute.String("avatar_id", ev.AvatarID), attribute.String("messaging.message.id", messageID), attribute.Int("keys", len(ev.S3Keys)))
	err := p.deleteFiles(ctx, messageID, ev)
	endMessageSpan(span, err)
	return err
}

func (p *Processor) deleteFiles(ctx context.Context, messageID string, ev domain.AvatarDeleteEvent) error {
	if err := validateIDs(messageID, ev.AvatarID); err != nil {
		return err
	}
	keys := domain.ThumbnailKeysOf(ev.AvatarID)
	for _, k := range ev.S3Keys {
		if !domain.OwnsKey(ev.AvatarID, k) {
			return fmt.Errorf("%w: key %q does not belong to avatar %s", ErrPermanent, k, ev.AvatarID)
		}
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	if err := p.skipDuplicate(ctx, messageID); err != nil {
		return err
	}
	_, err := p.repo.Get(ctx, ev.AvatarID)
	if err == nil {
		return fmt.Errorf("%w: avatar %s is not deleted", ErrPermanent, ev.AvatarID)
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err := p.store.Delete(ctx, keys); err != nil {
		return fmt.Errorf("delete files: %w", err)
	}
	return p.repo.MarkProcessed(ctx, messageID)
}

// MarkFailed records that processing gave up. A missing avatar is not an error, and an
// avatar whose thumbnails are already complete keeps its status.
func (p *Processor) MarkFailed(ctx context.Context, avatarID string) error {
	a, err := p.repo.Get(ctx, avatarID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if a.ProcessingStatus == domain.ProcessingCompleted {
		return nil
	}
	err = p.repo.SetProcessingStatus(ctx, avatarID, domain.ProcessingFailed)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	return err
}
