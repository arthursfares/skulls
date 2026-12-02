package main

import (
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

// NOTE. newIPLimiter allows each key one request per `every`, with bursts of
// up to `burst`.
func newIPLimiter(every time.Duration, burst int) *ipLimiter {
	l := &ipLimiter{limiters: make(map[string]*rate.Limiter), every: every, burst: burst}
	go l.cleanup()
	return l
}

// NOTE. cleanup prevents the map from growing unbounded from one-off IPs.
func (l *ipLimiter) cleanup() {
	for range time.Tick(10 * time.Minute) {
		l.mu.Lock()
		l.limiters = make(map[string]*rate.Limiter)
		l.mu.Unlock()
	}
}

// NOTE. getLimiter returns (creating if needed) the limiter for one key.
func (l *ipLimiter) getLimiter(key string) *rate.Limiter {
	l.mu.Lock()
	defer l.mu.Unlock()
	lim, ok := l.limiters[key]
	if !ok {
		lim = rate.NewLimiter(rate.Every(l.every), l.burst)
		l.limiters[key] = lim
	}
	return lim
}

func clientIP(r *http.Request) string {
	// Trust X-Forwarded-For only because Caddy sits in front and sets it
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		parts := strings.Split(fwd, ",")
		return strings.TrimSpace(parts[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil { return r.RemoteAddr }
	return host
}


// ~5 requests per minute with a burst of 5, per IP
var authLimiter = newIPLimiter(12*time.Second, 5)


func rateLimited(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)
		if !authLimiter.getLimiter(ip).Allow() {
			writeError(w, http.StatusTooManyRequests, "too many attempts, slow down")
			return
		}
		h(w, r)
	}
}

// NOTE. allowedOrigins comes from ALLOWED_ORIGINS, a comma-separated list of
// browser origins (e.g. "https://skulls.vercel.app,https://app.example.com")
// allowed to call the REST API cross-origin. Empty means no CORS headers at
// all, so only same-origin browsers (and non-browser clients like the TUI)
// can use the API.
var allowedOrigins = parseOrigins(os.Getenv("ALLOWED_ORIGINS"))

func parseOrigins(raw string) map[string]bool {
	origins := make(map[string]bool)
	for _, o := range strings.Split(raw, ",") {
		o = strings.TrimRight(strings.TrimSpace(o), "/")
		if o != "" { origins[o] = true }
	}
	return origins
}

// NOTE. cors lets the web client, hosted on another origin, call /api/*. The
// client sends an Authorization header and JSON bodies, so browsers send an
// OPTIONS preflight first; that is answered here without reaching the handlers.
// /ws doesn't need this: the WebSocket upgrader does its own origin check.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && allowedOrigins[origin] {
			h := w.Header()
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Origin", origin)
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
				h.Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
