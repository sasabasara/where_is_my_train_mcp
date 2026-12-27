package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"whereismytrain/internal/env"
	"whereismytrain/internal/tools"
)

// running is a server started with serve on a free local port.
type running struct {
	url    string
	stdout *lockedBuffer
	cancel context.CancelFunc
	done   chan error
}

func startServing(t *testing.T, d Deps) *running {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &running{url: "http://" + ln.Addr().String(), stdout: &lockedBuffer{}, done: make(chan error, 1)}
	clock := &fakeClock{now: time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC)}
	d.Env = &env.Env{Now: clock.Now, Log: env.NewLogger(r.stdout, r.stdout)}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() { r.done <- serve(ctx, d, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(15 * time.Second):
			t.Error("serve did not return")
		}
	})
	return r
}

// waitForLine waits until a logged line contains text, and returns that line.
func (r *running) waitForLine(t *testing.T, text string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, line := range r.stdout.Lines() {
			if strings.Contains(line, text) {
				return line
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no log line with %q in:\n%s", text, r.stdout.String())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestServeLogsStartRunsTheHooksAndStops(t *testing.T) {
	t.Setenv("PORT", "")
	var mu sync.Mutex
	started := map[string]bool{}
	pollingStopped := make(chan struct{})
	mark := func(name string) {
		mu.Lock()
		defer mu.Unlock()
		started[name] = true
	}
	r := startServing(t, Deps{
		Tools: &fakeTools{},
		StartPolling: func(ctx context.Context) {
			mark("polling")
			<-ctx.Done() // a poller runs until the server stops
			close(pollingStopped)
		},
		LoadStationInfo: func(context.Context) error { mark("stations"); return nil },
		LoadGTFS:        func(context.Context) error { mark("gtfs"); return nil },
	})

	if got, want := r.waitForLine(t, "server_start"), `{"event":"server_start","timestamp":"2026-12-26T18:00:00.000Z","port":3000,"version":"2.0.0","go":"`+runtime.Version()+`"}`; got != want {
		t.Errorf("server_start:\n got %s\nwant %s", got, want)
	}
	if lines := r.stdout.Lines(); !strings.Contains(lines[0], "server_start") {
		t.Errorf("first line logged: %s", lines[0])
	}
	if got, want := r.waitForLine(t, "gtfs_loaded"), `{"event":"gtfs_loaded","timestamp":"2026-12-26T18:00:00.000Z","success":true}`; got != want {
		t.Errorf("gtfs_loaded:\n got %s\nwant %s", got, want)
	}

	// It serves.
	resp, err := http.Get(r.url + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"status":"ok"`) {
		t.Errorf("GET /: %d %s", resp.StatusCode, body)
	}

	r.cancel()
	if err := <-r.done; err != nil {
		t.Errorf("serve returned %v", err)
	}
	r.done <- nil // for the cleanup
	select {
	case <-pollingStopped:
	case <-time.After(5 * time.Second):
		t.Error("the poller's context was not cancelled")
	}
	mu.Lock()
	defer mu.Unlock()
	if !started["polling"] || !started["stations"] || !started["gtfs"] {
		t.Errorf("hooks run: %v", started)
	}
	if last := r.stdout.Lines(); last[len(last)-1] != `{"event":"server_stop","timestamp":"2026-12-26T18:00:00.000Z"}` {
		t.Errorf("last line logged: %s", last[len(last)-1])
	}
	if _, err := http.Get(r.url + "/"); err == nil {
		t.Error("still serving after stop")
	}
}

func TestServeLogsLoadFailures(t *testing.T) {
	t.Setenv("PORT", "8123") // from the environment the port is logged as text, as TypeScript did
	r := startServing(t, Deps{
		LoadStationInfo: func(context.Context) error { return errors.New("data.ny.gov: 503") },
		LoadGTFS:        func(context.Context) error { return errors.New(`GTFS download failed: "timeout"`) },
	})
	if got := r.waitForLine(t, "server_start"); !strings.Contains(got, `"port":"8123","version":"2.0.0"`) {
		t.Errorf("server_start: %s", got)
	}
	if got, want := r.waitForLine(t, "gtfs_loaded"), `{"event":"gtfs_loaded","timestamp":"2026-12-26T18:00:00.000Z","success":false,"error":"GTFS download failed: \"timeout\""}`; got != want {
		t.Errorf("gtfs_loaded:\n got %s\nwant %s", got, want)
	}
	if got, want := r.waitForLine(t, "station_info_loaded"), `{"event":"station_info_loaded","timestamp":"2026-12-26T18:00:00.000Z","success":false,"error":"data.ny.gov: 503"}`; got != want {
		t.Errorf("station_info_loaded:\n got %s\nwant %s", got, want)
	}
	// The server runs regardless.
	resp, err := http.Get(r.url + "/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /: %v", err)
	}
	resp.Body.Close()
}

func TestServeWithoutHooks(t *testing.T) {
	r := startServing(t, Deps{})
	r.waitForLine(t, "server_start")
	resp, err := http.Post(r.url+"/mcp", "application/json", strings.NewReader(pingBody))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, line := range r.stdout.Lines() {
		if strings.Contains(line, "gtfs_loaded") || strings.Contains(line, "station_info") {
			t.Errorf("logged without a hook: %s", line)
		}
	}
}

// A request in flight when the stop signal comes is answered before the
// server goes away.
func TestRequestsInFlightFinishOnShutdown(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	fake := &fakeTools{answer: func(string, json.RawMessage) (tools.Result, error) {
		close(entered)
		<-release
		return tools.Result{Text: okText}, nil
	}}
	r := startServing(t, Deps{Tools: fake})

	type answer struct {
		status int
		body   string
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		req, _ := http.NewRequest("POST", r.url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_status"}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			answered <- answer{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		answered <- answer{resp.StatusCode, string(body), err}
	}()

	<-entered
	r.cancel() // SIGTERM
	select {
	case err := <-r.done:
		t.Fatalf("serve returned (%v) while a request was in flight", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	got := <-answered
	if got.err != nil || got.status != 200 || !strings.Contains(got.body, `"structuredContent"`) {
		t.Errorf("the request in flight: %+v", got)
	}
	if err := <-r.done; err != nil {
		t.Errorf("serve returned %v", err)
	}
	r.done <- nil
}

func TestHTTPServerTimeouts(t *testing.T) {
	srv := newHTTPServer(http.NotFoundHandler())
	if srv.ReadHeaderTimeout != 10*time.Second || srv.ReadTimeout != 30*time.Second || srv.WriteTimeout != 60*time.Second || srv.IdleTimeout != 120*time.Second {
		t.Errorf("timeouts: %v %v %v %v", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
}

// Run listens on PORT and stops on SIGTERM, which Railway sends on a redeploy.
func TestRunListensOnPORTAndStopsOnSIGTERM(t *testing.T) {
	// A port that is free right now.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(probe.Addr().String())
	probe.Close()
	t.Setenv("PORT", port)

	stdout := &lockedBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- Run(context.Background(), Deps{Env: &env.Env{Now: time.Now, Log: env.NewLogger(stdout, stdout)}})
	}()
	// Up: by then Run is also listening for the signal.
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get("http://127.0.0.1:" + port + "/")
		if err == nil {
			resp.Body.Close()
			break
		}
		select {
		case err := <-done:
			t.Fatalf("Run returned early: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("not serving on PORT %s: %v", port, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(stdout.String(), `"event":"server_start"`) || !strings.Contains(stdout.String(), `"port":"`+port+`"`) {
		t.Errorf("log: %s", stdout.String())
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop on SIGTERM")
	}
	if !strings.Contains(stdout.String(), `"event":"server_stop"`) {
		t.Errorf("no server_stop logged: %s", stdout.String())
	}
}

func TestRunFailsOnAPortItCannotUse(t *testing.T) {
	t.Setenv("PORT", "not-a-port")
	if err := Run(context.Background(), Deps{}); err == nil {
		t.Error("Run returned nil")
	}
}
