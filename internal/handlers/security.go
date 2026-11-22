package handlers

import (
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/go-chi/httprate"

	"github.com/magicelemental11/gophprofile/internal/domain"
)

// Security holds the request limits, the CORS policy and the proxies whose X-Forwarded-For names the client.
// Zero limits disable rate limiting; no trusted proxies means the TCP peer is the client.
type Security struct {
	CORSAllowedOrigins []string
	RateLimitRPS       int
	UploadRateLimit    int
	TrustedProxies     []netip.Prefix
}

var imagePath = regexp.MustCompile(`^/api/v1/(avatars/[^/]+|users/[^/]+/avatar)$`)

func corsHandler(allowed []string) func(http.Handler) http.Handler {
	allowAll := slices.Contains(allowed, "*")
	return cors.Handler(cors.Options{
		AllowOriginFunc: func(r *http.Request, origin string) bool {
			if allowAll || slices.Contains(allowed, origin) {
				return true
			}
			method := r.Method
			if method == http.MethodOptions {
				method = r.Header.Get("Access-Control-Request-Method")
			}
			return method == http.MethodGet && imagePath.MatchString(r.URL.Path)
		},
		AllowedMethods: []string{http.MethodGet, http.MethodPost, http.MethodDelete},
		AllowedHeaders: []string{"Content-Type", "X-User-ID"},
		ExposedHeaders: []string{"Location", "ETag", "Retry-After"},
		MaxAge:         300,
	})
}

func clientIP(trusted []netip.Prefix) func(http.Handler) http.Handler {
	if len(trusted) == 0 {
		return middleware.ClientIPFromRemoteAddr
	}
	cidrs := make([]string, len(trusted))
	for i, p := range trusted {
		cidrs[i] = p.String()
	}
	fromXFF := middleware.ClientIPFromXFF(cidrs...)
	return func(next http.Handler) http.Handler {
		fromPeer := middleware.ClientIPFromRemoteAddr(next)
		return fromXFF(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if middleware.GetClientIPAddr(r.Context()).IsValid() {
				next.ServeHTTP(w, r)
				return
			}
			fromPeer.ServeHTTP(w, r)
		}))
	}
}

func rateLimit(limit int, window time.Duration) func(http.Handler) http.Handler {
	if limit <= 0 {
		return func(next http.Handler) http.Handler { return next }
	}
	return httprate.LimitBy(limit, window,
		func(r *http.Request) (string, error) {
			return httprate.CanonicalizeIP(middleware.GetClientIP(r.Context())), nil
		},
		httprate.WithLimitHandler(func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusTooManyRequests, "Too many requests", "")
		}),
	)
}

func noSniff(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

func writeInvalidUser(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, "Invalid user id", "")
}

func validUserPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !domain.ValidUserID(pathParam(r, "user_id")) {
			writeInvalidUser(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}
