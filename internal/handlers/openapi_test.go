package handlers

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/legacy"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/magicelemental11/gophprofile/internal/domain"
	"github.com/magicelemental11/gophprofile/internal/health"
)

func TestDocumentation(t *testing.T) {
	obs := &fakeObserver{}
	h := NewRouter(Deps{Logger: discardLogger(), Metrics: obs})

	spec := httptest.NewRecorder()
	h.ServeHTTP(spec, httptest.NewRequest(http.MethodGet, "/openapi.yaml", nil))
	require.Equal(t, http.StatusOK, spec.Code)
	assert.Equal(t, "application/yaml", spec.Header().Get("Content-Type"))
	assert.Equal(t, "nosniff", spec.Header().Get("X-Content-Type-Options"))
	assert.Contains(t, spec.Body.String(), "openapi: 3.1.")

	ui := httptest.NewRecorder()
	h.ServeHTTP(ui, httptest.NewRequest(http.MethodGet, "/swagger/", nil))
	require.Equal(t, http.StatusOK, ui.Code)
	assert.Equal(t, "text/html; charset=utf-8", ui.Header().Get("Content-Type"))
	assert.Equal(t, "nosniff", ui.Header().Get("X-Content-Type-Options"))
	_, script, found := strings.Cut(ui.Body.String(), "<script>")
	require.True(t, found, "missing Swagger initializer")
	script, _, found = strings.Cut(script, "</script>")
	require.True(t, found, "unclosed Swagger initializer")
	hash := sha256.Sum256([]byte(script))
	assert.Contains(t, ui.Header().Get("Content-Security-Policy"), "'sha256-"+base64.StdEncoding.EncodeToString(hash[:])+"'")
	assert.Contains(t, script, "/openapi.yaml")
	assert.Zero(t, obs.started)
	assert.Empty(t, obs.finished)
}

func TestDocumentationRateLimit(t *testing.T) {
	h := NewRouter(Deps{
		Logger:   discardLogger(),
		Avatars:  &fakeService{},
		Security: Security{RateLimitRPS: 2},
	})
	get := func(path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}

	assert.Equal(t, http.StatusOK, get("/swagger/"))
	assert.Equal(t, http.StatusOK, get("/openapi.yaml"))
	assert.Equal(t, http.StatusTooManyRequests, get("/openapi.yaml"))
	assert.Equal(t, http.StatusNotFound, get("/api/v1/avatars/missing/metadata"))
}

func TestOpenAPIRoutes(t *testing.T) {
	web, err := NewWeb(testWebFS)
	require.NoError(t, err)
	d := Deps{Logger: discardLogger(), Web: web}
	doc := loadOpenAPI(t, NewRouter(d))
	require.NoError(t, doc.Validate(t.Context()))

	var registered []string
	require.NoError(t, chi.Walk(routes(d), func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if path != "/" && !strings.HasPrefix(path, "/web/") && path != "/openapi.yaml" && path != "/swagger/" {
			registered = append(registered, method+" "+path)
		}
		return nil
	}))

	var documented []string
	for path, item := range doc.Paths.Map() {
		for method := range item.Operations() {
			documented = append(documented, method+" "+path)
		}
	}
	assert.ElementsMatch(t, registered, documented)
}

func TestOpenAPIResponses(t *testing.T) {
	const id = "a1037ed4-878c-4611-a078-9454c9390db2"
	var stopping atomic.Bool
	stopping.Store(true)
	h := NewRouter(Deps{
		Logger:   discardLogger(),
		Health:   map[string]health.Pinger{"storage": failingPinger{}},
		Stopping: &stopping,
		Avatars: &fakeService{
			avatars: map[string]domain.Avatar{id: {
				ID: id, UserID: "gopher", FileName: "cat.png", MimeType: "image/png", SizeBytes: 120,
				Width: 100, Height: 100, CreatedAt: created, UpdatedAt: created,
			}},
			uploadErr: domain.ErrTooLarge,
			readErr:   &domain.UnavailableError{RetryAfter: 15 * time.Second},
		},
	})
	router, err := legacy.NewRouter(loadOpenAPI(t, h))
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		req  *http.Request
		code int
	}{
		{"metadata", httptest.NewRequest(http.MethodGet, "/api/v1/avatars/"+id+"/metadata", nil), http.StatusOK},
		{"empty list", httptest.NewRequest(http.MethodGet, "/api/v1/users/other/avatars", nil), http.StatusOK},
		{"upload too large", multipartRequest(t, "file", []byte("png bytes")), http.StatusRequestEntityTooLarge},
		{"storage unavailable", httptest.NewRequest(http.MethodGet, "/api/v1/avatars/"+id, nil), http.StatusServiceUnavailable},
		{"degraded", httptest.NewRequest(http.MethodGet, "/health", nil), http.StatusServiceUnavailable},
		{"stopping", httptest.NewRequest(http.MethodGet, "/readyz", nil), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route, params, err := router.FindRoute(tc.req)
			require.NoError(t, err)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tc.req)
			require.Equal(t, tc.code, rec.Code)
			input := &openapi3filter.ResponseValidationInput{
				RequestValidationInput: &openapi3filter.RequestValidationInput{Request: tc.req, PathParams: params, Route: route},
				Status:                 rec.Code,
				Header:                 rec.Header(),
				Options:                &openapi3filter.Options{IncludeResponseStatus: true},
			}
			require.NoError(t, openapi3filter.ValidateResponse(t.Context(), input.SetBodyBytes(rec.Body.Bytes())))
		})
	}
}

func loadOpenAPI(t *testing.T, h http.Handler) *openapi3.T {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.yaml", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	doc, err := openapi3.NewLoader().LoadFromData(rec.Body.Bytes())
	require.NoError(t, err)
	return doc
}
