package handlers

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/magicelemental11/gophprofile/internal/domain"
)

func secureRouter(t *testing.T, svc *fakeService, sec Security) http.Handler {
	t.Helper()
	web, err := NewWeb(testWebFS)
	require.NoError(t, err)
	return NewRouter(Deps{Logger: slog.New(slog.DiscardHandler), Avatars: svc, Uploads: &svc.uploads, Web: web, Security: sec})
}

func do(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestUploadRateLimitSharedByAPIAndWeb(t *testing.T) {
	h := secureRouter(t, &fakeService{}, Security{UploadRateLimit: 2})

	assert.Equal(t, http.StatusCreated, do(h, multipartRequest(t, "file", []byte("img"))).Code)
	assert.Equal(t, http.StatusSeeOther, do(h, webUploadRequest(t, "gopher", []byte("img"))).Code)

	rec := do(h, multipartRequest(t, "file", []byte("img")))
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.JSONEq(t, `{"error":"Too many requests"}`, rec.Body.String())
	assert.Equal(t, "60", rec.Header().Get("Retry-After"))
	assert.Equal(t, http.StatusTooManyRequests, do(h, webUploadRequest(t, "gopher", []byte("img"))).Code)

	other := multipartRequest(t, "file", []byte("img"))
	other.RemoteAddr = "198.51.100.7:4000"
	assert.Equal(t, http.StatusCreated, do(h, other).Code)
}

func TestRateLimitRPS(t *testing.T) {
	svc := &fakeService{avatars: map[string]domain.Avatar{"a1": testAvatar()}}
	h := secureRouter(t, svc, Security{RateLimitRPS: 2})
	for range 2 {
		assert.Equal(t, http.StatusOK, do(h, httptest.NewRequest(http.MethodGet, "/api/v1/avatars/a1/metadata", nil)).Code)
	}
	rec := do(h, httptest.NewRequest(http.MethodGet, "/api/v1/avatars/a1/metadata", nil))
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "1", rec.Header().Get("Retry-After"))
	assert.Equal(t, http.StatusOK, do(h, httptest.NewRequest(http.MethodGet, "/health", nil)).Code)
}

func preflight(path, origin, method string) *http.Request {
	req := httptest.NewRequest(http.MethodOptions, path, nil)
	req.Header.Set("Origin", origin)
	req.Header.Set("Access-Control-Request-Method", method)
	req.Header.Set("Access-Control-Request-Headers", "X-User-ID, Content-Type")
	return req
}

func TestCORSPreflight(t *testing.T) {
	h := secureRouter(t, &fakeService{}, Security{CORSAllowedOrigins: []string{"https://app.example"}})

	rec := do(h, preflight("/api/v1/avatars", "https://app.example", http.MethodPost))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "https://app.example", rec.Header().Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "POST", rec.Header().Get("Access-Control-Allow-Methods"))
	assert.Contains(t, strings.ToLower(rec.Header().Get("Access-Control-Allow-Headers")), "x-user-id")

	rec = do(h, preflight("/api/v1/avatars/a1", "https://evil.example", http.MethodDelete))
	assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))

	rec = do(h, preflight("/api/v1/avatars/a1", "https://app.example", http.MethodPut))
	assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
}

func TestCORSImagesOpenToAnyOrigin(t *testing.T) {
	svc := &fakeService{avatars: map[string]domain.Avatar{"a1": testAvatar()}}
	h := secureRouter(t, svc, Security{CORSAllowedOrigins: []string{"https://app.example"}})

	for _, path := range []string{"/api/v1/avatars/a1", "/api/v1/users/gopher/avatar"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Origin", "https://blog.example")
		rec := do(h, req)
		assert.Equal(t, http.StatusOK, rec.Code, path)
		assert.Equal(t, "https://blog.example", rec.Header().Get("Access-Control-Allow-Origin"), path)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/avatars/a1/metadata", nil)
	req.Header.Set("Origin", "https://blog.example")
	assert.Empty(t, do(h, req).Header().Get("Access-Control-Allow-Origin"))
}

func TestInvalidUserIDHeader(t *testing.T) {
	for _, uid := range []string{"a b", "<script>", "юзер", strings.Repeat("x", 256)} {
		upload := multipartRequest(t, "file", []byte("img"))
		upload.Header.Set("X-User-ID", uid)
		for _, req := range []*http.Request{upload, deleteRequest("/api/v1/avatars/a1", uid), deleteRequest("/api/v1/users/gopher/avatar", uid)} {
			svc := &fakeService{}
			rec := serve(svc, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "%s %s", req.Method, req.URL.Path)
			assert.JSONEq(t, `{"error":"Invalid user id"}`, rec.Body.String())
			assert.Nil(t, svc.uploaded)
			assert.Empty(t, svc.deleted.requester)
		}
	}
}

func TestInvalidUserIDInPath(t *testing.T) {
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/v1/users/a%20b/avatar", nil),
		httptest.NewRequest(http.MethodGet, "/api/v1/users/%3Cscript%3E/avatars", nil),
		deleteRequest("/api/v1/users/a%2Fb/avatar", "gopher"),
	} {
		rec := serve(&fakeService{}, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, req.URL.String())
		assert.JSONEq(t, `{"error":"Invalid user id"}`, rec.Body.String())
	}
}

func TestWebUploadInvalidUserID(t *testing.T) {
	svc := &fakeService{}
	rec := serveWeb(t, svc, webUploadRequest(t, "a b", []byte("img")))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "Invalid user ID")
	assert.Nil(t, svc.uploaded)
	assert.Equal(t, 1, svc.uploads.rejected)
}

func TestImageSecurityHeaders(t *testing.T) {
	svc := &fakeService{avatars: map[string]domain.Avatar{"a1": testAvatar()}}
	for _, path := range []string{"/api/v1/avatars/a1", "/api/v1/users/gopher/avatar"} {
		rec := serve(svc, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"), path)
		assert.Equal(t, "inline", rec.Header().Get("Content-Disposition"), path)
	}
	svc.openErr = domain.ErrNotFound
	rec := serve(svc, httptest.NewRequest(http.MethodGet, "/api/v1/users/nobody/avatar", nil))
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "inline", rec.Header().Get("Content-Disposition"))
}

func TestClientIP(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}
	tests := map[string]struct {
		trusted []netip.Prefix
		remote  string
		xff     []string
		want    string
	}{
		"trusted proxy":         {trusted, "10.0.0.5:4000", []string{"203.0.113.9"}, "203.0.113.9"},
		"untrusted spoofed xff": {trusted, "198.51.100.7:4000", []string{"203.0.113.9"}, "198.51.100.7"},
		"proxy chain":           {trusted, "10.0.0.5:4000", []string{"192.0.2.1, 203.0.113.9, 10.1.2.3"}, "203.0.113.9"},
		"split headers":         {trusted, "10.0.0.5:4000", []string{"192.0.2.1", "203.0.113.9"}, "203.0.113.9"},
		"ipv6":                  {trusted, "[fd00::1]:4000", []string{"2001:db8::1"}, "2001:db8::1"},
		"v4-mapped peer":        {trusted, "[::ffff:10.0.0.5]:4000", []string{"203.0.113.9"}, "203.0.113.9"},
		"no xff":                {trusted, "10.0.0.5:4000", nil, "10.0.0.5"},
		"only proxies in xff":   {trusted, "10.0.0.5:4000", []string{"10.0.0.6"}, "10.0.0.5"},
		"garbage xff":           {trusted, "10.0.0.5:4000", []string{"nope"}, "10.0.0.5"},
		"nothing trusted":       {nil, "10.0.0.5:4000", []string{"203.0.113.9"}, "10.0.0.5"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			h := NewRouter(Deps{
				Logger:   slog.New(slog.NewJSONHandler(&buf, nil)),
				Security: Security{TrustedProxies: tt.trusted},
			})
			req := httptest.NewRequest(http.MethodGet, "/health", nil)
			req.RemoteAddr = tt.remote
			for _, v := range tt.xff {
				req.Header.Add("X-Forwarded-For", v)
			}
			do(h, req)

			var rec map[string]any
			require.NoError(t, json.Unmarshal(buf.Bytes(), &rec))
			assert.Equal(t, tt.want, rec["client_ip"])
		})
	}
}

func TestUploadRateLimitBehindProxy(t *testing.T) {
	h := secureRouter(t, &fakeService{}, Security{
		UploadRateLimit: 1,
		TrustedProxies:  []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")},
	})
	upload := func(remote, xff string) int {
		req := multipartRequest(t, "file", []byte("img"))
		req.RemoteAddr = remote
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		return do(h, req).Code
	}

	assert.Equal(t, http.StatusCreated, upload("10.42.0.7:5000", "203.0.113.9"))
	assert.Equal(t, http.StatusTooManyRequests, upload("10.42.0.7:5000", "203.0.113.9"))
	assert.Equal(t, http.StatusCreated, upload("10.42.0.7:5000", "203.0.113.10"))

	assert.Equal(t, http.StatusCreated, upload("198.51.100.7:4000", "192.0.2.1"))
	assert.Equal(t, http.StatusTooManyRequests, upload("198.51.100.7:4000", "192.0.2.2"))
}
