package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/alerts"
	"whereismytrain/internal/env"
	"whereismytrain/internal/feeds"
	"whereismytrain/internal/gtfsrt"
	"whereismytrain/internal/stations"
	"whereismytrain/internal/tools"
)

const cancelSecret = "zq-secret"

// startCall sends a 2026-07-28 tool call. hangUp closes its connection; the
// answer, or nil, arrives on the channel.
func startCall(t *testing.T, ts *testServer, tool, arguments string) (hangUp func(), answer chan []byte) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{` + newProtocolMeta + `,"name":"` + tool + `","arguments":` + arguments + `}}`
	req, err := http.NewRequestWithContext(ctx, "POST", ts.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range jsonHeaders {
		req.Header.Set(k, v)
	}
	headers := newProtocolHeaders("tools/call", tool)
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	answer = make(chan []byte, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			answer <- nil
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		answer <- data
	}()
	return cancel, answer
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("still waiting: %s", what)
		}
	}
}

type callerFunc func(ctx context.Context, name string, args json.RawMessage) (tools.Result, error)

func (f callerFunc) Call(ctx context.Context, name string, args json.RawMessage) (tools.Result, error) {
	return f(ctx, name, args)
}

// A tool that is waiting when its 2026-07-28 client hangs up sees its context
// end, and the call is logged as canceled, not as a failure.
func TestHangingUpCancelsTheTool(t *testing.T) {
	entered, seen := make(chan struct{}), make(chan error, 1)
	ts := newTestServer(t)
	ts.app.d.Tools = callerFunc(func(ctx context.Context, _ string, args json.RawMessage) (tools.Result, error) {
		close(entered)
		select {
		case <-ctx.Done():
			seen <- ctx.Err()
			return tools.Result{}, errors.New("gave up on " + string(args))
		case <-time.After(5 * time.Second):
			seen <- nil
			return tools.Result{Text: okText}, nil
		}
	})
	hangUp, answer := startCall(t, ts, "find_station", `{"query":"`+cancelSecret+`"}`)
	<-entered
	hangUp()
	if data := <-answer; data != nil {
		t.Fatalf("the client got an answer: %s", data)
	}
	if err := <-seen; !errors.Is(err, context.Canceled) {
		t.Fatalf("the tool's context after the client left: %v", err)
	}
	waitUntil(t, "the request event", func() bool { return ts.eventCount() == 1 })
	waitUntil(t, "the tool line", func() bool { return strings.Contains(ts.stdout.String(), "[Tool] find_station canceled\n") })
	if event := ts.lastEvent(t); event["statusCode"] != float64(499) || event["success"] != false || event["toolName"] != "find_station" {
		t.Errorf("event: %v", event)
	}
	log := ts.stdout.String() + ts.stderr.String()
	if strings.Contains(log, cancelSecret) || strings.Contains(log, " error") {
		t.Errorf("log:\n%s", log)
	}
}

// heldMTA answers every feed, but not before release is closed or the request
// is given up.
type heldMTA struct {
	release chan struct{}
	mu      sync.Mutex
	started int
	aborted int
}

func (m *heldMTA) RoundTrip(req *http.Request) (*http.Response, error) {
	m.mu.Lock()
	m.started++
	m.mu.Unlock()
	select {
	case <-m.release:
	case <-req.Context().Done():
		m.mu.Lock()
		m.aborted++
		m.mu.Unlock()
		return nil, req.Context().Err()
	}
	body := `{"entity":[]}`
	if !strings.HasSuffix(req.URL.Path, ".json") {
		feed, err := proto.Marshal(&gtfsrt.FeedMessage{Header: &gtfsrt.FeedHeader{
			GtfsRealtimeVersion: proto.String("2.0"), Timestamp: proto.Uint64(uint64(time.Now().Unix()))}})
		if err != nil {
			return nil, err
		}
		body = string(feed)
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func (m *heldMTA) counts() (started, aborted int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.started, m.aborted
}

// With the real tools: one rider hangs up while the feeds load. A second rider
// waiting for the same load still gets it, and nothing counts as a feed failure.
func TestHangingUpLeavesSharedFetchesAlone(t *testing.T) {
	mta := &heldMTA{release: make(chan struct{})}
	ts := newTestServer(t, func(d *Deps) {
		e := &env.Env{Now: time.Now, HTTP: &http.Client{Transport: mta}, CacheDir: t.TempDir(), Log: d.Env.Log}
		stationService, feedService := stations.New(e), feeds.New(e)
		t.Cleanup(feedService.Close)
		d.Env = e
		d.Tools = tools.New(tools.Deps{Env: e, Stations: stationService, Feeds: feedService, Alerts: alerts.New(e, feedService, stationService)})
	})
	const upstream = 9 // eight train feeds and the alerts

	hangUp, first := startCall(t, ts, "service_status", `{}`)
	waitUntil(t, "the downloads to start", func() bool { n, _ := mta.counts(); return n == upstream })
	_, second := startCall(t, ts, "service_status", `{}`)
	waitUntil(t, "the second call", func() bool { return strings.Count(ts.stdout.String(), "service_status called") == 2 })

	hangUp()
	if data := <-first; data != nil {
		t.Fatalf("the first client got an answer: %s", data)
	}
	// The first call ends while the downloads are still held.
	waitUntil(t, "the first call to end", func() bool { return strings.Contains(ts.stdout.String(), "[Tool] service_status canceled\n") })
	close(mta.release)

	var got struct {
		Result struct {
			IsError           bool
			StructuredContent struct {
				Status string
				Data   map[string]any
			}
		}
	}
	data := <-second
	if err := json.Unmarshal(data, &got); err != nil || got.Result.IsError || got.Result.StructuredContent.Status != "success" {
		t.Fatalf("the second client got %s (%v)", data, err)
	}
	if strings.Contains(string(data), "failedFeeds\":[\"") || strings.Contains(string(data), "staleFeeds\":[\"") {
		t.Errorf("feeds marked as failed: %s", data)
	}
	// A third call is served from the cache the shared load filled.
	_, third := startCall(t, ts, "service_status", `{}`)
	if data := <-third; !strings.Contains(string(data), `"success"`) {
		t.Errorf("the third client got %s", data)
	}
	if started, aborted := mta.counts(); started != upstream || aborted != 0 {
		t.Errorf("%d downloads started and %d aborted, want %d and 0", started, aborted, upstream)
	}
	// The SDK may note that the first answer could not be delivered; nothing else.
	for _, line := range ts.stderr.Lines() {
		if !strings.HasPrefix(line, "[MCP] sdk: WARN transport.go:") {
			t.Errorf("error log: %s", line)
		}
	}
}
