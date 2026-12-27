package difftest

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"whereismytrain/internal/env"
)

// Transport is an http.RoundTripper that answers every request from the active corpus.
// A request for a URL the corpus does not have fails and is remembered: it means the code under
// test asked upstream for something the TypeScript server never asks for (or spelled a URL
// differently, e.g. "nyct/gtfs" for "nyct%2Fgtfs"), which is a test failure, not a network call.
type Transport struct {
	mu       sync.Mutex
	corpus   *Corpus
	requests []string
	unknown  []string
}

// Use makes c the corpus that answers from now on.
func (t *Transport) Use(c *Corpus) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.corpus = c
}

// Active returns the corpus that currently answers, or nil before the first Use.
func (t *Transport) Active() *Corpus {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.corpus
}

// RoundTrip implements http.RoundTripper. It never blocks and never touches the network.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	url := req.URL.String()
	t.mu.Lock()
	c := t.corpus
	var rec *Recorded
	var ok bool
	if c != nil {
		rec, ok = c.Lookup(url)
	}
	switch {
	case c == nil:
		t.unknown = append(t.unknown, req.Method+" "+url+" (before any corpus was active)")
	case req.Method != http.MethodGet:
		ok = false
		t.unknown = append(t.unknown, req.Method+" "+url+" (only GET is recorded)")
	case !ok:
		t.unknown = append(t.unknown, req.Method+" "+url+" (not in corpus "+c.Name+")")
	default:
		t.requests = append(t.requests, rec.Key)
	}
	t.mu.Unlock()
	if c == nil || !ok {
		return nil, fmt.Errorf("difftest: %s %s is not a recorded upstream request", req.Method, url)
	}
	header := http.Header{}
	if rec.ContentType != "" {
		header.Set("Content-Type", rec.ContentType)
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", rec.Status, http.StatusText(rec.Status)),
		StatusCode:    rec.Status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(rec.Body)),
		ContentLength: int64(len(rec.Body)),
		Request:       req,
	}, nil
}

// TakeRequests returns the keys of the requests answered since the last call, sorted, and forgets them.
func (t *Transport) TakeRequests() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.requests
	t.requests = nil
	sort.Strings(out)
	return out
}

// Unknown returns every request that could not be answered from a corpus.
func (t *Transport) Unknown() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.unknown...)
}

// LogLine is one line the server logged. Stream is "out" (console.log / console.info) or
// "err" (console.error / console.warn).
type LogLine struct {
	Stream string
	Text   string
}

// LogBuffer collects what the code under test writes to env.Log, in order.
type LogBuffer struct {
	mu      sync.Mutex
	lines   []LogLine
	partial map[string]string
}

type logWriter struct {
	buf    *LogBuffer
	stream string
}

func (w logWriter) Write(p []byte) (int, error) {
	w.buf.mu.Lock()
	defer w.buf.mu.Unlock()
	text := w.buf.partial[w.stream] + string(p)
	for {
		line, rest, found := strings.Cut(text, "\n")
		if !found {
			break
		}
		w.buf.lines = append(w.buf.lines, LogLine{Stream: w.stream, Text: line})
		text = rest
	}
	w.buf.partial[w.stream] = text
	return len(p), nil
}

// Take returns the lines logged since the last call and forgets them.
func (b *LogBuffer) Take() []LogLine {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.lines
	b.lines = nil
	return out
}

// Harness is the outside world of one server instance under test: recorded upstream answers,
// a clock the test controls, a private cache directory and captured logs.
//
// The clock is the synctest bubble's fake time.Now plus a fixed offset, chosen when the first
// corpus becomes active so that Env.Now() equals that corpus's capture time. Timers the code
// under test creates (time.AfterFunc, time.NewTimer, context.WithTimeout, time.Sleep) run on the
// same fake clock, so advancing it in the test fires them exactly when the TypeScript server's
// timers fired. A Harness must therefore be created and used inside one synctest bubble.
type Harness struct {
	Env       *env.Env
	Transport *Transport
	Logs      *LogBuffer
	offset    atomic.Int64 // nanoseconds added to the bubble's time.Now
}

// NewHarness builds the environment for one server instance. The cache directory is a fresh
// temporary directory that the test removes when it ends.
func NewHarness(t testing.TB) *Harness {
	t.Helper()
	h := &Harness{Transport: &Transport{}, Logs: &LogBuffer{partial: map[string]string{}}}
	h.Env = &env.Env{
		Now:      h.Now,
		HTTP:     &http.Client{Transport: h.Transport},
		CacheDir: t.TempDir(),
		Log:      env.NewLogger(logWriter{h.Logs, "out"}, logWriter{h.Logs, "err"}),
	}
	return h
}

// Now is the fake wall clock handed to the code under test as Env.Now.
func (h *Harness) Now() time.Time {
	return time.Now().Add(time.Duration(h.offset.Load()))
}

// NowMs is Now in Unix milliseconds (what Date.now() was for the TypeScript server).
func (h *Harness) NowMs() int64 { return h.Now().UnixMilli() }

// SetClock makes Now return at this moment. Only the offset changes: timers already set keep
// their remaining durations.
func (h *Harness) SetClock(at time.Time) {
	h.offset.Store(int64(at.Sub(time.Now())))
}
