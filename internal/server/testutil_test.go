package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"whereismytrain/internal/env"
	"whereismytrain/internal/tools"
)

// ---- a fake tools.Caller ----

type toolCall struct {
	Name string
	Args string
}

type fakeTools struct {
	mu    sync.Mutex
	calls []toolCall
	// answer decides the outcome of a call; nil answers with okTextFor(name).
	answer func(name string, args json.RawMessage) (tools.Result, error)
}

const okText = `{"status":"success","data":{"activeTrips":3,"activeAlerts":1},"message":"ok","metadata":{"timestamp":1,"source":"MTA data feeds; may not be real time"}}`

// okTextFor is a small result that fits the tool's output schema: okText,
// except for the tools whose data has required members.
func okTextFor(tool string) string {
	data := map[string]string{
		"nearest_station":               `[]`,
		"subway_alerts":                 `{"total":0,"returned":0,"alerts":[]}`,
		"elevator_and_escalator_status": `{"total":0,"returned":0,"outages":[]}`,
	}[tool]
	if data == "" {
		return okText
	}
	return `{"status":"success","data":` + data + `,"message":"ok","metadata":{"timestamp":1,"source":"MTA data feeds; may not be real time"}}`
}

func (f *fakeTools) Call(_ context.Context, name string, args json.RawMessage) (tools.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, toolCall{name, string(args)})
	answer := f.answer
	f.mu.Unlock()
	if answer == nil {
		return tools.Result{Text: okTextFor(name)}, nil
	}
	return answer(name, args)
}

func (f *fakeTools) Calls() []toolCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]toolCall(nil), f.calls...)
}

func (f *fakeTools) setAnswer(answer func(name string, args json.RawMessage) (tools.Result, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = answer
	f.calls = nil
}

// ---- log capture and a clock that only moves when told to ----

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// Lines returns the complete lines written so far.
func (b *lockedBuffer) Lines() []string {
	s := strings.TrimSuffix(b.String(), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// ---- the server under test ----

type testServer struct {
	*httptest.Server
	app    *app
	tools  *fakeTools
	stdout *lockedBuffer // events and plain lines
	stderr *lockedBuffer // errors
	clock  *fakeClock
}

const (
	linesText         = `{"description":"NYC Subway Lines Reference (MTA static GTFS)","lines":[{"id":"A","name":"A","longName":"8 Avenue Express","color":"#0062CF","textColor":"#FFFFFF"}]}`
	majorStationsText = `{"description":"Major NYC Subway Transfer Stations","stations":[]}`
)

func newTestServer(t *testing.T, configure ...func(*Deps)) *testServer {
	t.Helper()
	ts := &testServer{
		tools:  &fakeTools{},
		stdout: &lockedBuffer{},
		stderr: &lockedBuffer{},
		clock:  &fakeClock{now: time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC)},
	}
	d := Deps{
		Env:               &env.Env{Now: ts.clock.Now, Log: env.NewLogger(ts.stdout, ts.stderr)},
		Tools:             ts.tools,
		LinesJSON:         func(context.Context) (string, error) { return linesText, nil },
		MajorStationsJSON: func(context.Context) (string, error) { return majorStationsText, nil },
	}
	for _, c := range configure {
		c(&d)
	}
	ts.app = newApp(d)
	ts.Server = httptest.NewServer(ts.app)
	t.Cleanup(ts.Close)
	return ts
}

// requestEvents returns the wide events logged so far (lines with a requestId).
func (ts *testServer) requestEvents(t *testing.T) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, line := range ts.stdout.Lines() {
		if !strings.HasPrefix(line, `{"requestId"`) {
			continue
		}
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("request event is not JSON: %v\n%s", err, line)
		}
		events = append(events, e)
	}
	return events
}

func (ts *testServer) lastEvent(t *testing.T) map[string]any {
	t.Helper()
	events := ts.requestEvents(t)
	if len(events) == 0 {
		t.Fatalf("no request event logged; stdout:\n%s", ts.stdout.String())
	}
	return events[len(events)-1]
}

// ---- raw HTTP exchanges ----

type httpRequest struct {
	Method  string
	Path    string
	Headers map[string]string
	Body    []byte
}

type httpResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

// JSON decodes the body, failing the test when it is not JSON.
func (r *httpResponse) JSON(t *testing.T) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(r.Body, &v); err != nil {
		t.Fatalf("response is not JSON (%v): %d %q", err, r.Status, truncate(string(r.Body), 300))
	}
	return v
}

var jsonHeaders = map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}

func (ts *testServer) do(t *testing.T, req httpRequest) *httpResponse {
	t.Helper()
	var body io.Reader
	if req.Body != nil {
		body = bytes.NewReader(req.Body)
	}
	r, err := http.NewRequest(req.Method, ts.URL+req.Path, body)
	if err != nil {
		t.Fatal(err)
	}
	// Go's client adds a User-Agent of its own unless told not to.
	r.Header.Set("User-Agent", "")
	for k, v := range req.Headers {
		r.Header.Set(k, v)
	}
	logged := ts.eventCount()
	// No transparent gzip, and no connection kept from one request to the next.
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	defer client.CloseIdleConnections()
	resp, err := client.Do(r)
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.Path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: reading the response: %v", req.Method, req.Path, err)
	}
	// The request is logged when the handler is done, which can be after the
	// client has the whole answer. Wait for it, so tests can read the log.
	if req.Method != http.MethodOptions {
		deadline := time.Now().Add(5 * time.Second)
		for ts.eventCount() <= logged {
			if time.Now().After(deadline) {
				t.Fatalf("%s %s: the request was not logged", req.Method, req.Path)
			}
			time.Sleep(time.Millisecond)
		}
	}
	return &httpResponse{Status: resp.StatusCode, Header: resp.Header, Body: data}
}

// eventCount is the number of request events logged so far.
func (ts *testServer) eventCount() int {
	return strings.Count(ts.stdout.String(), `{"requestId":"`)
}

// post sends one JSON-RPC message (any JSON text) to /mcp.
func (ts *testServer) post(t *testing.T, body string, extraHeaders ...string) *httpResponse {
	t.Helper()
	headers := map[string]string{}
	for k, v := range jsonHeaders {
		headers[k] = v
	}
	for i := 0; i+1 < len(extraHeaders); i += 2 {
		headers[extraHeaders[i]] = extraHeaders[i+1]
	}
	return ts.do(t, httpRequest{Method: "POST", Path: "/mcp", Headers: headers, Body: []byte(body)})
}

// ---- what the reference server answered (testdata/protocol-exchanges, see exchange_test.go) ----

type exchange struct {
	Name    string `json:"name"`
	Note    string `json:"note"`
	Request struct {
		Method     string            `json:"method"`
		Path       string            `json:"path"`
		Headers    map[string]string `json:"headers"`
		Body       json.RawMessage   `json:"body"`
		BodyText   *string           `json:"bodyText"`
		BodyBase64 *string           `json:"bodyBase64"`
		BodyGen    *struct {
			Prefix string `json:"prefix"`
			Fill   string `json:"fill"`
			Count  int    `json:"count"`
			Suffix string `json:"suffix"`
		} `json:"bodyGen"`
		BodyBytes *int `json:"bodyBytes"`
	} `json:"request"`
	Response struct {
		Status        int               `json:"status"`
		Headers       map[string]string `json:"headers"`
		BodyBytes     int               `json:"bodyBytes"`
		Body          json.RawMessage   `json:"body"`
		BodySameAs    string            `json:"bodySameAs"` // the body is stored with that exchange
		BodyText      *string           `json:"bodyText"`
		BodyTruncated *string           `json:"bodyTruncated"`
	} `json:"response"`
	// What the reference server logged for the request: its wide event (with
	// the request id, time and duration zeroed) and its "[Tool] ..." lines.
	Log struct {
		Event     *string  `json:"event"`
		ToolLines []string `json:"toolLines"`
	} `json:"log"`
}

// request rebuilds the recorded request byte for byte.
func (e *exchange) request(t *testing.T) httpRequest {
	t.Helper()
	req := httpRequest{Method: e.Request.Method, Path: e.Request.Path, Headers: e.Request.Headers}
	switch {
	case e.Request.Body != nil:
		var buf bytes.Buffer
		if err := json.Compact(&buf, e.Request.Body); err != nil {
			t.Fatal(err)
		}
		req.Body = buf.Bytes()
	case e.Request.BodyText != nil:
		req.Body = []byte(*e.Request.BodyText)
	case e.Request.BodyBase64 != nil:
		data, err := base64.StdEncoding.DecodeString(*e.Request.BodyBase64)
		if err != nil {
			t.Fatal(err)
		}
		req.Body = data
	case e.Request.BodyGen != nil:
		g := e.Request.BodyGen
		req.Body = []byte(g.Prefix + strings.Repeat(g.Fill, g.Count) + g.Suffix)
	}
	if e.Request.BodyBytes != nil && len(req.Body) != *e.Request.BodyBytes {
		t.Fatalf("%s: rebuilt request body is %d bytes, the recorded one was %d", e.Name, len(req.Body), *e.Request.BodyBytes)
	}
	return req
}

// responseJSON is the reference server's JSON answer, decoded.
func (e *exchange) responseJSON(t *testing.T) any {
	t.Helper()
	if e.Response.Body == nil {
		t.Fatalf("%s: the recorded answer is not JSON", e.Name)
	}
	var v any
	if err := json.Unmarshal(e.Response.Body, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func loadExchanges(t *testing.T) map[string]*exchange {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("testdata", "protocol-exchanges", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no recorded exchanges in testdata/protocol-exchanges (%v)", err)
	}
	out := map[string]*exchange{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var e exchange
		if err := json.Unmarshal(data, &e); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if e.Name+".json" != filepath.Base(file) {
			t.Fatalf("%s holds the exchange %q", file, e.Name)
		}
		out[e.Name] = &e
	}
	for _, e := range out {
		if other := e.Response.BodySameAs; other != "" {
			if out[other] == nil || out[other].Response.Body == nil {
				t.Fatalf("%s: body stored with %q, which has none", e.Name, other)
			}
			e.Response.Body = out[other].Response.Body
		}
	}
	return out
}

func loadExchange(t *testing.T, name string) *exchange {
	t.Helper()
	e, ok := loadExchanges(t)[name]
	if !ok {
		t.Fatalf("no recorded exchange %q", name)
	}
	return e
}

// ---- JSON helpers ----

// at walks decoded JSON: at(v, "result", "tools", 0, "name").
func at(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, step := range path {
		switch key := step.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("at %v: %T is not an object", step, v)
			}
			v = m[key]
		case int:
			a, ok := v.([]any)
			if !ok || key >= len(a) {
				t.Fatalf("at %v: not an array of that length (%T)", step, v)
			}
			v = a[key]
		}
	}
	return v
}

func mustJSON(t *testing.T, text string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("bad JSON in test: %v\n%s", err, text)
	}
	return v
}

func pretty(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

// diffJSON lists where two decoded JSON values differ, as paths.
func diffJSON(path string, want, got any) []string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{path + ": want an object, got " + short(got)}
		}
		keys := map[string]bool{}
		for k := range w {
			keys[k] = true
		}
		for k := range g {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		var out []string
		for _, k := range sorted {
			wv, inW := w[k]
			gv, inG := g[k]
			switch {
			case !inG:
				out = append(out, path+"."+k+": missing, want "+short(wv))
			case !inW:
				out = append(out, path+"."+k+": unexpected "+short(gv))
			default:
				out = append(out, diffJSON(path+"."+k, wv, gv)...)
			}
		}
		return out
	case []any:
		g, ok := got.([]any)
		if !ok {
			return []string{path + ": want an array, got " + short(got)}
		}
		if len(w) != len(g) {
			return []string{path + ": want " + short(len(w)) + " elements, got " + short(len(g))}
		}
		var out []string
		for i := range w {
			out = append(out, diffJSON(path+"["+short(i)+"]", w[i], g[i])...)
		}
		return out
	}
	if !reflect.DeepEqual(want, got) {
		return []string{path + ": want " + short(want) + ", got " + short(got)}
	}
	return nil
}

func short(v any) string {
	b, _ := json.Marshal(v)
	return truncate(string(b), 200)
}

// readGolden decodes a JSON file from testdata.
func readGolden(t *testing.T, name string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}
