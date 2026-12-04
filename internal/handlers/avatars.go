package handlers

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/magicelemental11/gophprofile/internal/domain"
	"github.com/magicelemental11/gophprofile/internal/service"
)

const multipartOverhead = 1 << 20

//go:embed assets/placeholder.png
var placeholder []byte

// AvatarService is the use-case layer the API calls.
type AvatarService interface {
	MaxSize() int64
	Upload(ctx context.Context, userID, fileName string, r io.Reader) (domain.Avatar, error)
	Get(ctx context.Context, id string) (domain.Avatar, error)
	List(ctx context.Context, userID string) ([]domain.Avatar, error)
	Open(ctx context.Context, id string, size domain.Size, format domain.Format) (service.Image, error)
	OpenLatest(ctx context.Context, userID string, size domain.Size, format domain.Format) (service.Image, error)
	Delete(ctx context.Context, requesterID, avatarID string) error
	DeleteCurrent(ctx context.Context, requesterID, userID string) error
}

type api struct {
	svc     AvatarService
	uploads UploadObserver
	log     *slog.Logger
}

type uploadResponse struct {
	ID        string    `json:"id"`
	UserID    string    `json:"user_id"`
	URL       string    `json:"url"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

type dimensions struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type thumbnail struct {
	Size domain.Size `json:"size"`
	URL  string      `json:"url"`
}

type metadataResponse struct {
	ID         string      `json:"id"`
	UserID     string      `json:"user_id"`
	FileName   string      `json:"file_name"`
	MimeType   string      `json:"mime_type"`
	Size       int64       `json:"size"`
	Dimensions dimensions  `json:"dimensions"`
	Thumbnails []thumbnail `json:"thumbnails"`
	Status     string      `json:"status"`
	URL        string      `json:"url"`
	CreatedAt  time.Time   `json:"created_at"`
	UpdatedAt  time.Time   `json:"updated_at"`
}

func avatarURL(id string) string {
	return "/api/v1/avatars/" + id
}

func metadata(a domain.Avatar) metadataResponse {
	thumbs := []thumbnail{}
	for _, s := range domain.ThumbnailSizes {
		if _, ok := a.ThumbnailKeys[s]; ok {
			thumbs = append(thumbs, thumbnail{Size: s, URL: avatarURL(a.ID) + "?size=" + string(s)})
		}
	}
	return metadataResponse{
		ID: a.ID, UserID: a.UserID, FileName: a.FileName, MimeType: a.MimeType, Size: a.SizeBytes,
		Dimensions: dimensions{Width: a.Width, Height: a.Height},
		Thumbnails: thumbs,
		Status:     a.Status(),
		URL:        avatarURL(a.ID),
		CreatedAt:  a.CreatedAt,
		UpdatedAt:  a.UpdatedAt,
	}
}

func pathParam(r *http.Request, name string) string {
	v := chi.URLParam(r, name)
	if r.URL.RawPath == "" {
		return v
	}
	if u, err := url.PathUnescape(v); err == nil {
		return u
	}
	return v
}

func userID(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get("X-User-ID"))
}

func requireUserID(w http.ResponseWriter, r *http.Request) (string, bool) {
	uid := userID(r)
	if uid == "" {
		writeError(w, http.StatusBadRequest, "Missing X-User-ID header", "")
		return "", false
	}
	if !domain.ValidUserID(uid) {
		writeInvalidUser(w)
		return "", false
	}
	return uid, true
}

func (h *api) upload(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	uid, ok := requireUserID(w, r)
	if !ok {
		h.uploads.ObserveUpload(r.Context(), domain.OutcomeRejected, time.Since(start))
		return
	}
	file, err := filePart(w, r, h.svc.MaxSize())
	if err != nil {
		h.uploads.ObserveUpload(r.Context(), domain.OutcomeRejected, time.Since(start))
		h.fail(w, r, err)
		return
	}
	defer file.Close()
	a, err := h.svc.Upload(r.Context(), uid, file.FileName(), file)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Location", avatarURL(a.ID))
	writeJSON(w, http.StatusCreated, uploadResponse{
		ID: a.ID, UserID: a.UserID, URL: avatarURL(a.ID), Status: a.Status(), CreatedAt: a.CreatedAt,
	})
}

var (
	errNotMultipart = errors.New("not a multipart form")
	errNoFile       = errors.New("missing file field")
)

func filePart(w http.ResponseWriter, r *http.Request, maxSize int64) (*multipart.Part, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxSize+multipartOverhead)
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, errNotMultipart
	}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return nil, errNoFile
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", domain.ErrIncompleteUpload, err)
		}
		if part.FormName() == "file" {
			return part, nil
		}
		_ = part.Close()
	}
}

func parseVariant(r *http.Request) (domain.Size, domain.Format, error) {
	size, err := domain.ParseSize(r.URL.Query().Get("size"))
	if err != nil {
		return "", "", err
	}
	format, err := domain.ParseFormat(r.URL.Query().Get("format"))
	if err != nil {
		return "", "", err
	}
	return size, format, nil
}

func (h *api) image(w http.ResponseWriter, r *http.Request) {
	size, format, err := parseVariant(r)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	img, err := h.svc.Open(r.Context(), pathParam(r, "id"), size, format)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.sendImage(w, r, img, cacheImmutable)
}

func (h *api) userImage(w http.ResponseWriter, r *http.Request) {
	size, format, err := parseVariant(r)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	img, err := h.svc.OpenLatest(r.Context(), pathParam(r, "user_id"), size, format)
	if errors.Is(err, domain.ErrNotFound) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Content-Disposition", "inline")
		w.Header().Set("Cache-Control", cacheRevalidate)
		_, _ = w.Write(placeholder)
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.sendImage(w, r, img, cacheRevalidate)
}

const (
	cacheImmutable  = "public, max-age=86400"
	cacheRevalidate = "no-cache"
)

func (h *api) sendImage(w http.ResponseWriter, r *http.Request, img service.Image, cacheControl string) {
	if etagMatches(r.Header.Get("If-None-Match"), img.ETag) {
		setCacheHeaders(w, img, cacheControl)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if r.Method == http.MethodHead {
		setImageHeaders(w, img, cacheControl)
		return
	}
	body, err := img.Open(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	defer body.Close()
	setImageHeaders(w, img, cacheControl)
	if written, err := io.Copy(w, body); err != nil {
		if written == 0 {
			w.Header().Del("ETag")
			w.Header().Del("Cache-Control")
			w.Header().Del("Content-Disposition")
			h.fail(w, r, err)
			return
		}
		h.log.WarnContext(r.Context(), "send image", slog.Any("error", err))
		panic(http.ErrAbortHandler)
	}
}

func setCacheHeaders(w http.ResponseWriter, img service.Image, cacheControl string) {
	w.Header().Set("ETag", img.ETag)
	w.Header().Set("Cache-Control", cacheControl)
}

func setImageHeaders(w http.ResponseWriter, img service.Image, cacheControl string) {
	setCacheHeaders(w, img, cacheControl)
	w.Header().Set("Content-Type", img.ContentType)
	w.Header().Set("Content-Disposition", "inline")
}

func etagMatches(header, etag string) bool {
	for _, tag := range strings.Split(header, ",") {
		tag = strings.TrimSpace(tag)
		if tag == "*" || (tag != "" && strings.TrimPrefix(tag, "W/") == etag) {
			return true
		}
	}
	return false
}

func (h *api) metadata(w http.ResponseWriter, r *http.Request) {
	a, err := h.svc.Get(r.Context(), pathParam(r, "id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, metadata(a))
}

func (h *api) list(w http.ResponseWriter, r *http.Request) {
	avatars, err := h.svc.List(r.Context(), pathParam(r, "user_id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	resp := make([]metadataResponse, 0, len(avatars))
	for _, a := range avatars {
		resp = append(resp, metadata(a))
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *api) delete(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUserID(w, r)
	if !ok {
		return
	}
	h.respondDeleted(w, r, h.svc.Delete(r.Context(), uid, pathParam(r, "id")))
}

func (h *api) deleteCurrent(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUserID(w, r)
	if !ok {
		return
	}
	h.respondDeleted(w, r, h.svc.DeleteCurrent(r.Context(), uid, pathParam(r, "user_id")))
}

func (h *api) respondDeleted(w http.ResponseWriter, r *http.Request, err error) {
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *api) fail(w http.ResponseWriter, r *http.Request, err error) {
	code, body := h.classify(r.Context(), err)
	setRetryAfter(w, err)
	writeJSON(w, code, body)
}

func setRetryAfter(w http.ResponseWriter, err error) {
	var ue *domain.UnavailableError
	if errors.As(err, &ue) && ue.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(ue.RetryAfter.Seconds()))))
	}
}

func (h *api) classify(ctx context.Context, err error) (int, errorBody) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, domain.ErrTooLarge), errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge, errorBody{Error: "File too large", MaxSize: h.svc.MaxSize()}
	case errors.Is(err, domain.ErrInvalidFormat):
		return http.StatusBadRequest, errorBody{Error: "Invalid file format", Details: "Supported formats: jpeg, png, webp"}
	case errors.Is(err, domain.ErrInvalidParam):
		return http.StatusBadRequest, errorBody{Error: "Invalid parameter", Details: err.Error()}
	case errors.Is(err, errNotMultipart):
		return http.StatusBadRequest, errorBody{Error: "Invalid multipart form"}
	case errors.Is(err, errNoFile):
		return http.StatusBadRequest, errorBody{Error: "Missing file field"}
	case errors.Is(err, domain.ErrIncompleteUpload):
		return http.StatusBadRequest, errorBody{Error: "Incomplete upload"}
	case errors.Is(err, domain.ErrNotFound):
		return http.StatusNotFound, errorBody{Error: "Avatar not found"}
	case errors.Is(err, domain.ErrForbidden):
		return http.StatusForbidden, errorBody{Error: "Forbidden", Details: "You can only delete your own avatars"}
	case errors.Is(err, domain.ErrUnavailable):
		return http.StatusServiceUnavailable, errorBody{Error: "Service temporarily unavailable"}
	default:
		h.log.ErrorContext(ctx, "request failed", slog.Any("error", err))
		return http.StatusInternalServerError, errorBody{Error: "Internal server error"}
	}
}
