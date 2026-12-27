package feeds

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/env"
	"whereismytrain/internal/gtfsrt"
)

// The tests run inside testing/synctest bubbles: timers (the 5-second retry,
// the 10-second request deadline, the poller) run on the bubble's virtual
// clock, and the fake MTA below answers without touching the network.

// testClock is the service's Date.now(): the bubble clock plus an offset, so
// that the test starts at a chosen date. Changing the offset is
// vi.setSystemTime: the date jumps and no timer fires.
type testClock struct{ offset atomic.Int64 }

func (c *testClock) Now() time.Time { return time.Now().Add(time.Duration(c.offset.Load())) }

// set is vi.setSystemTime(t).
func (c *testClock) set(t time.Time) { c.offset.Store(int64(t.Sub(time.Now()))) }

// jump is vi.setSystemTime(Date.now() + d).
func (c *testClock) jump(d time.Duration) { c.offset.Add(int64(d)) }

// seconds is Math.floor(Date.now() / 1000).
func (c *testClock) seconds() int64 { return c.Now().Unix() }

// advance is vi.advanceTimersByTimeAsync(d): time passes, timers fire, and the
// goroutines they start run until they finish or wait for something.
func advance(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

type responder func(req *http.Request) (*http.Response, error)

// fakeMTA is the vitest fetch mock: an http.RoundTripper that records every
// request and answers from the test's script.
type fakeMTA struct {
	clock *testClock

	mu sync.Mutex
	// calls are the requested resources (the last path element: "gtfs-ace",
	// "gtfs", "subway-alerts.json"), in order.
	calls []string
	// once are answers for the next requests, one each (mockImplementationOnce).
	once []scripted
	// respond answers every other request.
	respond responder
	// feeds are the snapshots served by serveFeeds, by resource.
	feeds map[string][]byte
	// latency is how long every request takes.
	latency time.Duration
	// seen records the requests themselves when set.
	seen []*http.Request
}

// scripted is the answer to one future request: the next one, or the next
// one for a given resource.
type scripted struct {
	resource string // "" for any
	respond  responder
}

func resource(req *http.Request) string { return path.Base(req.URL.Path) }

func (m *fakeMTA) RoundTrip(req *http.Request) (*http.Response, error) {
	m.mu.Lock()
	m.calls = append(m.calls, resource(req))
	m.seen = append(m.seen, req)
	respond := m.respond
	for i, s := range m.once {
		if s.resource == "" || s.resource == resource(req) {
			respond, m.once = s.respond, append(m.once[:i:i], m.once[i+1:]...)
			break
		}
	}
	latency := m.latency
	m.mu.Unlock()
	if latency > 0 {
		select {
		case <-time.After(latency):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	return respond(req)
}

// answer sets how requests are answered from now on.
func (m *fakeMTA) answer(r responder) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.respond = r
}

// delay sets how long requests take from now on.
func (m *fakeMTA) delay(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.latency = d
}

// requests is the number of requests made so far.
func (m *fakeMTA) requests() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

// requestsFor is the number of requests for one resource.
func (m *fakeMTA) requestsFor(name string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, call := range m.calls {
		if call == name {
			n++
		}
	}
	return n
}

// next queues the answer to the next request (mockImplementationOnce).
func (m *fakeMTA) next(r responder) { m.nextFor("", r) }

// nextFor queues the answer to the next request for one resource.
func (m *fakeMTA) nextFor(name string, r responder) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.once = append(m.once, scripted{name, r})
}

// set is feeds.set(name, feed): the feed is encoded now and served by serveFeeds.
func (m *fakeMTA) set(name string, feed *gtfsrt.FeedMessage) { m.setBytes(name, encode(feed)) }

func (m *fakeMTA) setBytes(name string, b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.feeds[name] = b
}

// serveFeeds answers with the snapshot set for the resource, or with an empty
// feed stamped with the current time.
func (m *fakeMTA) serveFeeds(req *http.Request) (*http.Response, error) {
	m.mu.Lock()
	b, ok := m.feeds[resource(req)]
	m.mu.Unlock()
	if !ok {
		b = encode(snapshotAt(m.clock.seconds()))
	}
	return respondBytes(b), nil
}

// held is a request that stays open until the test answers it.
type held struct{ answer chan *http.Response }

// holdNext makes the next request wait (mockImplementationOnce with a promise
// the test resolves later).
func (m *fakeMTA) holdNext() *held { return m.holdNextFor("") }

// holdNextFor makes the next request for one resource wait.
func (m *fakeMTA) holdNextFor(name string) *held {
	h := &held{answer: make(chan *http.Response, 1)}
	m.nextFor(name, func(req *http.Request) (*http.Response, error) {
		select {
		case res := <-h.answer:
			return res, nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	return h
}

func (h *held) finish(res *http.Response) { h.answer <- res }

func respondBytes(b []byte) *http.Response {
	return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(bytes.NewReader(b))}
}

// respondStatus is new Response(body, { status }): no status text.
func respondStatus(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func respondFeed(feed *gtfsrt.FeedMessage) *http.Response { return respondBytes(encode(feed)) }

// stalledBody never delivers: reads wait until the request is cancelled.
type stalledBody struct{ ctx context.Context }

func (b stalledBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}
func (stalledBody) Close() error { return nil }

func encode(feed *gtfsrt.FeedMessage) []byte {
	b, err := proto.Marshal(feed)
	if err != nil {
		panic(err)
	}
	return b
}

// lines is how many trips a snapshot has on a line.
type lines struct {
	route string
	n     int
}

// snapshotAt is the feedProtection.test.ts snapshot(routes, timestamp): n trips
// per line, each with two stops, 10 and 60 minutes after the timestamp.
func snapshotAt(timestamp int64, routes ...lines) *gtfsrt.FeedMessage {
	feed := &gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0"), Timestamp: proto.Uint64(uint64(timestamp))},
	}
	for _, r := range routes {
		for i := range r.n {
			id := fmt.Sprintf("%s-%d", r.route, i)
			feed.Entity = append(feed.Entity, &gtfsrt.FeedEntity{Id: proto.String(id), TripUpdate: &gtfsrt.TripUpdate{
				Trip: &gtfsrt.TripDescriptor{RouteId: proto.String(r.route), TripId: proto.String(id), StartDate: proto.String("20261011")},
				StopTimeUpdate: []*gtfsrt.TripUpdate_StopTimeUpdate{
					{StopId: proto.String("635N"), StopSequence: proto.Uint32(1), Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Time: proto.Int64(timestamp + 600)}},
					{StopId: proto.String("601N"), StopSequence: proto.Uint32(2), Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Time: proto.Int64(timestamp + 3600)}},
				},
			}})
		}
	}
	return feed
}

// logBuffer collects log lines; the service writes from several goroutines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// lines returns the complete lines written so far.
func (b *logBuffer) lines() []string {
	s := strings.TrimSuffix(b.String(), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// clear is mockClear().
func (b *logBuffer) clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// harness is one test's service with its fake MTA, clock and logs.
type harness struct {
	t     *testing.T
	clock *testClock
	mta   *fakeMTA
	// info is console.info / console.log, errors is console.error.
	info, errors *logBuffer
	svc          *Service
}

// newHarness must be called inside a synctest bubble. start is the date the
// service sees at that moment.
func newHarness(t *testing.T, start time.Time) *harness {
	t.Helper()
	clock := &testClock{}
	clock.set(start)
	mta := &fakeMTA{clock: clock, feeds: map[string][]byte{}}
	mta.respond = mta.serveFeeds
	h := &harness{t: t, clock: clock, mta: mta, info: &logBuffer{}, errors: &logBuffer{}}
	h.svc = New(&env.Env{
		Now:  clock.Now,
		HTTP: &http.Client{Transport: mta},
		Log:  env.NewLogger(h.info, h.errors),
	})
	t.Cleanup(h.svc.Close)
	return h
}

// snapshot is snapshot(routes) with the default timestamp: now.
func (h *harness) snapshot(routes ...lines) *gtfsrt.FeedMessage {
	return snapshotAt(h.clock.seconds(), routes...)
}

// fetch is await fetchMTAData(forceRefresh) for a call that must succeed.
func (h *harness) fetch(forceRefresh ...bool) *Data {
	h.t.Helper()
	data, err := h.svc.FetchMTAData(context.Background(), len(forceRefresh) > 0 && forceRefresh[0])
	if err != nil {
		h.t.Fatalf("FetchMTAData: %v", err)
	}
	return data
}

// fetchAll is Promise.all of n fetchMTAData() calls made at the same moment.
func (h *harness) fetchAll(n int) []*Data {
	h.t.Helper()
	results := make([]*Data, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { results[i], errs[i] = h.svc.FetchMTAData(context.Background(), false) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			h.t.Fatalf("FetchMTAData: %v", err)
		}
	}
	return results
}

// seed is the feedProtection.test.ts seed(): one accepted snapshot, 30 seconds ago.
func (h *harness) seed(name string, routes ...lines) {
	h.t.Helper()
	h.mta.set(name, h.snapshot(routes...))
	h.fetch()
	h.clock.jump(30 * time.Second)
}

// logged reports whether an info line containing s has been written.
func (h *harness) logged(s string) bool {
	synctest.Wait()
	return strings.Contains(h.info.String(), s)
}

// count is the number of trip updates on a line.
func count(data *Data, line string) int {
	n := 0
	for _, e := range data.Entity {
		if trip := e.GetTripUpdate().GetTrip(); trip != nil && trip.RouteId != nil && *trip.RouteId == line {
			n++
		}
	}
	return n
}

// find is data.entity.find(e => e.id === id).
func find(data *Data, id string) *gtfsrt.FeedEntity {
	for _, e := range data.Entity {
		if e.GetId() == id {
			return e
		}
	}
	return nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// readGzip returns the uncompressed content of a file under testdata.
func readGzip(t testing.TB, elem ...string) []byte {
	t.Helper()
	f, err := os.Open(filepath.Join(append([]string{"testdata"}, elem...)...))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// decodeFeed is the test's own decode of a saved feed.
func decodeFeed(t testing.TB, b []byte) *gtfsrt.FeedMessage {
	t.Helper()
	feed := &gtfsrt.FeedMessage{}
	if err := proto.Unmarshal(b, feed); err != nil {
		t.Fatal(err)
	}
	return feed
}
