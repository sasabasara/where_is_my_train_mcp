package server

import (
	"hash/maphash"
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
// rateLimitWindow: a fixed window that starts with the client's first request.
const (
	rateLimitMax    = 100
	rateLimitWindow = 60 * time.Second
	// rateLimitMaxKeys bounds the table. When it is full of live windows, new
	// clients are counted in rateLimitShared windows, each shared by the clients
	// whose key hashes to it.
	rateLimitMaxKeys = 10000
	rateLimitShared  = 64
)

type rateWindow struct {
	hits  int
	reset time.Time
}

type rateLimiter struct {
	now     func() time.Time
	maxKeys int
	seed    maphash.Seed

	mu        sync.Mutex
	clients   map[string]*rateWindow
	shared    [rateLimitShared]rateWindow
	lastSweep time.Time
}

func newRateLimiter(now func() time.Time) *rateLimiter {
	return &rateLimiter{now: now, maxKeys: rateLimitMaxKeys, seed: maphash.MakeSeed(), clients: map[string]*rateWindow{}}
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
	if since >= rateLimitWindow || since < 0 || (len(l.clients) >= l.maxKeys && since >= time.Second) {
		for k, w := range l.clients {
			if !now.Before(w.reset) {
				delete(l.clients, k)
			}
		}
		l.lastSweep = now
	}

	w := l.clients[key]
	if w == nil {
		w = &l.shared[maphash.String(l.seed, key)%rateLimitShared]
		if len(l.clients) < l.maxKeys {
			// A client that was counted in a shared window goes on from there:
			// its own window starts as a copy, which is renewed below when it
			// has ended. The copy can hold other clients' requests too.
			own := *w
			w = &own
			l.clients[key] = w
		}
	}
	if !now.Before(w.reset) {
		*w = rateWindow{reset: now.Add(rateLimitWindow)}
	}
	w.hits++
	remaining = max(rateLimitMax-w.hits, 0)
	resetSeconds = max(int(math.Ceil(w.reset.Sub(now).Seconds())), 0)
	return remaining, resetSeconds, w.hits > rateLimitMax
}

// setRateLimitHeaders writes the RateLimit headers in their "draft-7" form. The
// names are set directly: Go's own spelling would be "Ratelimit".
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
// IPv6 clients are keyed by their /56: one subscriber usually holds a whole
// prefix.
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
