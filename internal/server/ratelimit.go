package server

import (
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The /mcp endpoint allows each client rateLimitMax requests per
// rateLimitWindow, the policy the TypeScript server had (express-rate-limit):
// a fixed window that starts with the client's first request.
const (
	rateLimitMax    = 100
	rateLimitWindow = 60 * time.Second
	// rateLimitMaxKeys bounds the table. When it is full of live windows a new
	// client is let through uncounted rather than refused.
	rateLimitMaxKeys = 10000
)

type rateWindow struct {
	hits  int
	reset time.Time
}

type rateLimiter struct {
	now func() time.Time

	mu        sync.Mutex
	clients   map[string]*rateWindow
	lastSweep time.Time
}

func newRateLimiter(now func() time.Time) *rateLimiter {
	return &rateLimiter{now: now, clients: map[string]*rateWindow{}}
}

// hit counts one request for key. It returns how many requests remain in the
// window, the seconds until the window ends, and whether this request is over
// the limit.
func (l *rateLimiter) hit(key string) (remaining, resetSeconds int, limited bool) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	// Drop finished windows once per window, or once a second while the table
	// is full.
	since := now.Sub(l.lastSweep)
	if since >= rateLimitWindow || since < 0 || (len(l.clients) >= rateLimitMaxKeys && since >= time.Second) {
		for k, w := range l.clients {
			if !now.Before(w.reset) {
				delete(l.clients, k)
			}
		}
		l.lastSweep = now
	}

	w := l.clients[key]
	if w == nil || !now.Before(w.reset) {
		w = &rateWindow{reset: now.Add(rateLimitWindow)}
		if len(l.clients) < rateLimitMaxKeys {
			l.clients[key] = w
		}
	}
	w.hits++
	remaining = max(rateLimitMax-w.hits, 0)
	resetSeconds = max(int(math.Ceil(w.reset.Sub(now).Seconds())), 0)
	return remaining, resetSeconds, w.hits > rateLimitMax
}

// setRateLimitHeaders writes the headers express-rate-limit sent in its
// "draft-7" form, with their exact spelling.
func setRateLimitHeaders(h http.Header, remaining, resetSeconds int) {
	h["RateLimit-Policy"] = []string{strconv.Itoa(rateLimitMax) + ";w=" + strconv.Itoa(int(rateLimitWindow/time.Second))}
	h["RateLimit"] = []string{"limit=" + strconv.Itoa(rateLimitMax) + ", remaining=" + strconv.Itoa(remaining) + ", reset=" + strconv.Itoa(resetSeconds)}
}

// clientKey identifies the client for the rate limit: X-Real-IP, else the
// first X-Forwarded-For entry, else the connection's address. Behind Railway's
// proxy the connection is always the proxy; the proxy sets both headers itself.
func clientKey(r *http.Request) string {
	if key, ok := ipKey(r.Header.Get("X-Real-IP")); ok {
		return key
	}
	first, _, _ := strings.Cut(r.Header.Get("X-Forwarded-For"), ",")
	if key, ok := ipKey(first); ok {
		return key
	}
	if key, ok := ipKey(r.RemoteAddr); ok {
		return key
	}
	return r.RemoteAddr
}

// ipKey normalizes an address (with or without a port) to a rate-limit key.
// IPv6 clients are keyed by their /56, as express-rate-limit does: one
// subscriber usually holds a whole prefix.
func ipKey(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		host, _, splitErr := net.SplitHostPort(s)
		if splitErr != nil {
			return "", false
		}
		if addr, err = netip.ParseAddr(host); err != nil {
			return "", false
		}
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is6() {
		prefix, err := addr.Prefix(56)
		if err != nil {
			return "", false
		}
		return prefix.String(), true
	}
	return addr.String(), true
}
