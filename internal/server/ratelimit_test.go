package server

import (
	"fmt"
	"hash/maphash"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

const pingBody = `{"jsonrpc":"2.0","id":1,"method":"ping"}`

// The headers and the 429 are those of the reference server (see
// exchange_test.go): recorded from requests 1, 100 and 101 of one client within
// a minute.
func TestRateLimitHeadersMatchReference(t *testing.T) {
	first := loadExchange(t, "rate-limit-request-1")
	last := loadExchange(t, "rate-limit-request-100")
	over := loadExchange(t, "rate-limit-request-101")

	ts := newTestServer(t)
	var resp *httpResponse
	for i := 1; i <= 100; i++ {
		resp = ts.do(t, first.request(t))
		if resp.Status != 200 {
			t.Fatalf("request %d: %d %s", i, resp.Status, resp.Body)
		}
		want := first
		if i == 100 {
			want = last
		}
		if i == 1 || i == 100 {
			for _, name := range []string{"RateLimit", "RateLimit-Policy"} {
				if got, sent := resp.Header.Get(name), want.Response.Headers[strings.ToLower(name)]; got != sent || sent == "" {
					t.Errorf("request %d: %s = %q, the reference server sent %q", i, name, got, sent)
				}
			}
			if resp.Header.Get("Retry-After") != "" {
				t.Errorf("request %d: Retry-After on an allowed request", i)
			}
		}
	}

	// On the wire the names have this spelling (Go's own would be "Ratelimit").
	other := newTestServer(t)
	conn, err := net.Dial("tcp", other.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /mcp HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nAccept: application/json, text/event-stream\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		other.Listener.Addr(), len(pingBody), pingBody)
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"\r\nRateLimit-Policy: 100;w=60\r\n", "\r\nRateLimit: limit=100, remaining=99, reset=60\r\n"} {
		if !strings.Contains(string(raw), line) {
			t.Errorf("response lacks the header line %q:\n%s", line, raw)
		}
	}

	resp = ts.do(t, over.request(t))
	if resp.Status != 429 {
		t.Fatalf("request 101: %d %s", resp.Status, resp.Body)
	}
	if d := diffJSON("", over.responseJSON(t), resp.JSON(t)); d != nil {
		t.Errorf("429 body differs from the reference server's:\n%s", strings.Join(d, "\n"))
	}
	for _, name := range []string{"ratelimit", "ratelimit-policy", "retry-after", "content-type",
		"access-control-allow-methods", "access-control-allow-headers", "access-control-expose-headers"} {
		if got, want := resp.Header.Get(name), over.Response.Headers[name]; got != want || want == "" {
			t.Errorf("429 %s = %q, the reference server sent %q", name, got, want)
		}
	}
	// The request was not handled, and its body not read: the event has no
	// MCP method. The path is the request's; the recorded event has "/", the
	// path relative to /mcp.
	if !strings.Contains(*over.Log.Event, `"path":"/"`) {
		t.Fatalf("the recorded event is not what this test assumes: %s", *over.Log.Event)
	}
	got := normalizeEvent(eventLine(t, ts))
	want := expectedEvent(t, *over.Log.Event, `{"path":"/mcp","mcpMethod":null}`)
	if got != want {
		t.Errorf("429 event:\n got %s\nwant %s", got, want)
	}

	// Still refused until the minute is over; then a new window starts.
	ts.clock.Advance(59 * time.Second)
	if resp := ts.post(t, pingBody); resp.Status != 429 || resp.Header.Get("Retry-After") != "1" || resp.Header.Get("RateLimit") != "limit=100, remaining=0, reset=1" {
		t.Errorf("after 59s: %d, Retry-After %q, RateLimit %q", resp.Status, resp.Header.Get("Retry-After"), resp.Header.Get("RateLimit"))
	}
	ts.clock.Advance(time.Second)
	if resp := ts.post(t, pingBody); resp.Status != 200 || resp.Header.Get("RateLimit") != "limit=100, remaining=99, reset=60" {
		t.Errorf("after 60s: %d, RateLimit %q", resp.Status, resp.Header.Get("RateLimit"))
	}
}

// Only /mcp is limited, and preflights never are.
func TestRateLimitCoversOnlyMCP(t *testing.T) {
	ts := newTestServer(t)
	for i := 0; i < 101; i++ {
		ts.post(t, pingBody)
	}
	for _, req := range []httpRequest{
		{Method: "GET", Path: "/mcp"}, {Method: "DELETE", Path: "/mcp"}, {Method: "POST", Path: "/mcp/"}, {Method: "POST", Path: "/MCP"}, {Method: "POST", Path: "/mcp/extra"},
	} {
		if resp := ts.do(t, req); resp.Status != 429 {
			t.Errorf("%s %s over the limit: %d", req.Method, req.Path, resp.Status)
		}
	}
	// A refused request is logged with its own path.
	if got := ts.lastEvent(t)["path"]; got != "/mcp/*" {
		t.Errorf("logged path of the refused /mcp/extra: %v", got)
	}
	for _, req := range []httpRequest{
		{Method: "OPTIONS", Path: "/mcp"}, {Method: "GET", Path: "/"}, {Method: "GET", Path: "/.well-known/mcp/server-card.json"},
	} {
		resp := ts.do(t, req)
		if resp.Status != 200 || resp.Header.Get("RateLimit") != "" {
			t.Errorf("%s %s: %d, RateLimit %q", req.Method, req.Path, resp.Status, resp.Header.Get("RateLimit"))
		}
	}
	if resp := ts.do(t, httpRequest{Method: "GET", Path: "/nope"}); resp.Status != 404 {
		t.Errorf("GET /nope: %d", resp.Status)
	}
}

// Requests are counted before the body is read: a client over the limit gets 429
// whatever it sends. The reference server differs: it parsed the body first, so
// a body that failed to parse was answered 400 even over the limit, and never
// counted (recorded as rate-limit-invalid-json).
func TestRateLimitComesBeforeTheBody(t *testing.T) {
	recorded := loadExchange(t, "rate-limit-invalid-json")
	if recorded.Response.Status != 400 {
		t.Fatalf("the reference server answered %d", recorded.Response.Status)
	}
	ts := newTestServer(t)
	for i := 1; i <= 100; i++ {
		// Bodies that do not parse count too.
		if resp := ts.do(t, recorded.request(t)); resp.Status != 400 || resp.Header.Get("RateLimit") != fmt.Sprintf("limit=100, remaining=%d, reset=60", 100-i) {
			t.Fatalf("request %d: %d, RateLimit %q", i, resp.Status, resp.Header.Get("RateLimit"))
		}
	}
	if resp := ts.do(t, recorded.request(t)); resp.Status != 429 {
		t.Errorf("request 101 with an unparseable body: %d", resp.Status)
	}
	big := `{"text":"` + strings.Repeat("x", 110_000) + `"}`
	if resp := ts.post(t, big); resp.Status != 429 {
		t.Errorf("oversized body over the limit: %d", resp.Status)
	}
	if resp := ts.post(t, pingBody, "Content-Encoding", "gzip"); resp.Status != 429 {
		t.Errorf("compressed body over the limit: %d", resp.Status)
	}
}

// Clients are told apart by the address Railway's proxy reports, so one busy
// client does not use up another's allowance.
func TestRateLimitCountsEachClientSeparately(t *testing.T) {
	ts := newTestServer(t)
	exhaust := func(headers ...string) {
		t.Helper()
		for i := 0; i < 100; i++ {
			if resp := ts.post(t, pingBody, headers...); resp.Status != 200 {
				t.Fatalf("request %d with %v: %d", i+1, headers, resp.Status)
			}
		}
		if resp := ts.post(t, pingBody, headers...); resp.Status != 429 {
			t.Fatalf("request 101 with %v: %d", headers, resp.Status)
		}
	}
	remaining := func(headers ...string) string {
		t.Helper()
		return ts.post(t, pingBody, headers...).Header.Get("RateLimit")
	}

	exhaust("X-Real-IP", "203.0.113.7")
	if got := remaining("X-Real-IP", "203.0.113.8"); got != "limit=100, remaining=99, reset=60" {
		t.Errorf("another X-Real-IP: %s", got)
	}
	// X-Real-IP wins over X-Forwarded-For; the first X-Forwarded-For entry is the client.
	if got := remaining("X-Real-IP", "203.0.113.7", "X-Forwarded-For", "198.51.100.1"); got != "limit=100, remaining=0, reset=60" {
		t.Errorf("same X-Real-IP, other X-Forwarded-For: %s", got)
	}
	if got := remaining("X-Forwarded-For", "203.0.113.7, 100.64.0.9"); got != "limit=100, remaining=0, reset=60" {
		t.Errorf("X-Forwarded-For naming the exhausted client first: %s", got)
	}
	if got := remaining("X-Forwarded-For", "198.51.100.1, 203.0.113.7"); got != "limit=100, remaining=99, reset=60" {
		t.Errorf("X-Forwarded-For naming another client first: %s", got)
	}
	// Without either header: the connection's address (here always 127.0.0.1).
	if got := remaining(); got != "limit=100, remaining=99, reset=60" {
		t.Errorf("no proxy headers: %s", got)
	}
	if got := remaining(); got != "limit=100, remaining=98, reset=60" {
		t.Errorf("no proxy headers, second request: %s", got)
	}
	// A header that is not an address is not a key: the next source counts.
	if got := remaining("X-Real-IP", "unknown"); got != "limit=100, remaining=97, reset=60" {
		t.Errorf("X-Real-IP that is not an address: %s", got)
	}
	// IPv6 clients are counted per /56.
	if got := remaining("X-Real-IP", "2001:db8:1234:5600::1"); got != "limit=100, remaining=99, reset=60" {
		t.Errorf("IPv6: %s", got)
	}
	if got := remaining("X-Real-IP", "2001:db8:1234:56ff:ffff::2"); got != "limit=100, remaining=98, reset=60" {
		t.Errorf("IPv6 in the same /56: %s", got)
	}
	if got := remaining("X-Real-IP", "2001:db8:1234:5700::1"); got != "limit=100, remaining=99, reset=60" {
		t.Errorf("IPv6 in the next /56: %s", got)
	}
}

func TestIPKey(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.7":            "203.0.113.7",
		" 203.0.113.7 ":          "203.0.113.7",
		"203.0.113.7:51234":      "203.0.113.7",
		"::ffff:203.0.113.7":     "203.0.113.7",
		"[::1]:8080":             "::/56",
		"2001:db8:1234:56ab::1":  "2001:db8:1234:5600::/56",
		"fe80::1%eth0":           "fe80::/56",
		"[2001:db8::1%eth0]:443": "2001:db8::/56",
	} {
		if got, ok := ipKey(in); !ok || got != want {
			t.Errorf("ipKey(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "unknown", "203.0.113", "example.com:80", "1.2.3.4, 5.6.7.8"} {
		if got, ok := ipKey(in); ok {
			t.Errorf("ipKey(%q) = %q, want no key", in, got)
		}
	}
	r, _ := http.NewRequest("GET", "/mcp", nil)
	r.RemoteAddr = "10.0.0.5:4711"
	if got := clientKey(r); got != "10.0.0.5" {
		t.Errorf("clientKey from RemoteAddr: %q", got)
	}
	r.RemoteAddr = "@" // not an address (a unix socket, say): still one key
	if got := clientKey(r); got != "@" {
		t.Errorf("clientKey from an odd RemoteAddr: %q", got)
	}
}

func TestRateLimiterWindowsAndSweep(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC)}
	l := newRateLimiter(clock.Now)

	// A window starts with the client's first request and lasts a minute.
	if remaining, reset, limited := l.hit("a"); remaining != 99 || reset != 60 || limited {
		t.Errorf("first hit: %d %d %v", remaining, reset, limited)
	}
	clock.Advance(30500 * time.Millisecond)
	if remaining, reset, limited := l.hit("a"); remaining != 98 || reset != 30 || limited {
		t.Errorf("after 30.5s: %d %d %v", remaining, reset, limited) // 29.5s left, rounded up
	}
	l.hit("b") // b's window starts 30.5s after a's
	clock.Advance(29500 * time.Millisecond)
	if remaining, reset, _ := l.hit("a"); remaining != 99 || reset != 60 {
		t.Errorf("a after its minute: %d %d", remaining, reset)
	}
	if remaining, reset, _ := l.hit("b"); remaining != 98 || reset != 31 {
		t.Errorf("b inside its minute: %d %d", remaining, reset)
	}

	// Finished windows are dropped.
	clock.Advance(2 * time.Minute)
	l.hit("c")
	if len(l.clients) != 1 {
		t.Errorf("%d windows kept after all but one ended", len(l.clients))
	}
}

// When the table is full, the clients in it keep their counts, new ones are
// limited in shared windows, and ended windows make room again.
func TestRateLimiterWithAFullTable(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC)}
	l := newRateLimiter(clock.Now)
	l.maxKeys = 3
	use := func(key string, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			if _, _, limited := l.hit(key); limited {
				t.Fatalf("%s limited at request %d of %d", key, i+1, n)
			}
		}
	}
	limited := func(key string) bool {
		_, _, limited := l.hit(key)
		return limited
	}

	use("a", 60)
	clock.Advance(30 * time.Second)
	use("b", 1)
	use("c", 1)

	// A new client gets the usual allowance, and no more.
	use("newcomer", rateLimitMax)
	if !limited("newcomer") {
		t.Error("a client outside the full table is not limited")
	}
	// Many new clients together get at most what the shared windows allow, and
	// take no memory.
	passed := 0
	for i := 0; i < 3*rateLimitShared*rateLimitMax; i++ {
		if !limited(fmt.Sprint("flood-", i)) {
			passed++
		}
	}
	if passed > rateLimitShared*rateLimitMax {
		t.Errorf("%d requests of new clients passed", passed)
	}
	if len(l.clients) != 3 {
		t.Errorf("%d clients in a table for 3", len(l.clients))
	}
	// The clients in the table are not affected.
	use("a", rateLimitMax-60)
	if !limited("a") {
		t.Error("a client in the full table lost its count")
	}
	use("b", rateLimitMax-1)

	// a's window has ended, b's and c's have not: there is room for one.
	clock.Advance(30 * time.Second)
	if _, reset, limited := l.hit("late"); !limited || reset != 30 || l.clients["late"] == nil || l.clients["a"] != nil {
		t.Errorf("after one window ended: limited %v, reset %d, table %v", limited, reset, l.clients)
	}
	if !limited("b") {
		t.Error("b lost its count when room was made")
	}

	// A client whose window ends in a full table, between two sweeps, keeps its
	// place and is counted afresh.
	l.lastSweep = clock.Now().Add(29500 * time.Millisecond)
	clock.Advance(30 * time.Second)
	use("b", rateLimitMax)
	if !limited("b") || len(l.clients) != 3 {
		t.Errorf("b after its window ended: %d clients in the table", len(l.clients))
	}

	// Everything ends, the shared windows too.
	clock.Advance(2 * time.Minute)
	use("newcomer", rateLimitMax)
	if !limited("newcomer") || len(l.clients) != 1 {
		t.Errorf("after all windows ended: %d clients in the table", len(l.clients))
	}
	l.maxKeys = 1
	use("another", rateLimitMax)
}

// A client that moves from a shared window to one of its own keeps its count
// and its deadline.
func TestRateLimiterKeepsTheWindowWhenASlotFrees(t *testing.T) {
	for _, used := range []int{40, rateLimitMax} {
		clock := &fakeClock{now: time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC)}
		l := newRateLimiter(clock.Now)
		l.maxKeys = 1
		l.hit("first")
		clock.Advance(20 * time.Second)
		for i := 0; i < used; i++ {
			l.hit("rider")
		}
		if len(l.clients) != 1 || l.clients["rider"] != nil {
			t.Fatalf("the table is not full: %v", l.clients)
		}

		// first's window ends; rider's has 20 seconds left.
		clock.Advance(40 * time.Second)
		remaining, reset, limited := l.hit("rider")
		if l.clients["rider"] == nil || len(l.clients) != 1 {
			t.Fatalf("rider did not get the free place: %v", l.clients)
		}
		if remaining != max(rateLimitMax-used-1, 0) || reset != 20 || limited != (used == rateLimitMax) {
			t.Errorf("after %d requests: remaining %d, reset %d, limited %v", used, remaining, reset, limited)
		}
		// The shared window is left as it was, and is not the rider's any more.
		shared := l.shared[maphash.String(l.seed, "rider")%rateLimitShared]
		if shared.hits != used {
			t.Errorf("the shared window has %d hits, want %d", shared.hits, used)
		}
		// When the window ends, a full allowance.
		clock.Advance(20 * time.Second)
		if remaining, reset, _ := l.hit("rider"); remaining != 99 || reset != 60 {
			t.Errorf("next window: remaining %d, reset %d", remaining, reset)
		}
	}

	// Without a live shared window a client starts at zero.
	clock := &fakeClock{now: time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC)}
	l := newRateLimiter(clock.Now)
	if remaining, reset, _ := l.hit("new"); remaining != 99 || reset != 60 {
		t.Errorf("new client: remaining %d, reset %d", remaining, reset)
	}
}
