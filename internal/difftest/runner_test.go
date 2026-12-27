package difftest

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"whereismytrain/internal/env"
	"whereismytrain/internal/tools"
)

// miniServer is a few lines of "server" with the same moving parts as the real one: it reads the
// clock through Env, and one call arms a timer that, five seconds later, makes an upstream request
// and logs a feed_ event (the shape of the drop-protection retry).
type miniServer struct {
	e       *env.Env
	feedURL string
}

func (m *miniServer) Call(ctx context.Context, name string, args json.RawMessage) (tools.Result, error) {
	switch name {
	case "now":
		return tools.Result{Text: fmt.Sprintf(`{"now":%d}`, m.e.NowMs())}, nil
	case "arm":
		armedAt := m.e.NowMs()
		time.AfterFunc(5*time.Second, func() {
			resp, err := m.e.HTTP.Get(m.feedURL)
			if err != nil {
				m.e.Log.ErrLine("retry failed: " + err.Error())
				return
			}
			resp.Body.Close()
			m.e.Log.ErrLine("plain line on stderr")
			m.e.Log.Event(map[string]any{"event": "feed_recovered", "feed": "l", "heldForMs": m.e.NowMs() - armedAt, "timestamp": "volatile"})
		})
		return tools.Result{Text: `{"armed":true}`}, nil
	case "sleep":
		time.Sleep(2 * time.Second)
		return tools.Result{Text: `{"slept":true}`}, nil
	case "panic":
		panic("handler bug")
	}
	return tools.Result{}, fmt.Errorf("unknown tool %s", name)
}

func text(s string) *string { return &s }

// miniCase is written by hand, expected answers included, so the runner's handling of the clock,
// of timers, of logs and of upstream requests is checked against something other than the oracle.
func miniCase(t *testing.T) *Case {
	a, err := library.Corpus("A")
	if err != nil {
		t.Fatal(err)
	}
	T := a.CapturedAtMs
	now := func(ms int64) *string { return text(fmt.Sprintf(`{"now":%d}`, ms)) }
	steps := []Step{
		{Op: "note", Text: "a comment"},
		{Op: "corpus", Name: "A"},
		{Op: "call", Tool: "now", Args: json.RawMessage(`{}`)},
		{Op: "call", Tool: "arm", Args: json.RawMessage(`{"x":1}`), Tag: "mini.arm"},
		{Op: "advance", Ms: 4999},
		{Op: "call", Tool: "now"},
		{Op: "logs"},
		{Op: "advance", Ms: 1},
		{Op: "logs"},
		{Op: "call", Tool: "now", Args: json.RawMessage(`null`)},
		{Op: "corpus", Name: "B"},
		{Op: "advance", Ms: 60000},
		{Op: "call", Tool: "now", Args: json.RawMessage(`{}`)},
		{Op: "logs"},
	}
	expected := []Expected{
		{I: 0, Op: "note"},
		{I: 1, Op: "corpus", Now: T},
		{I: 2, Op: "call", Tool: "now", Text: now(T)},
		{I: 3, Op: "call", Tool: "arm", Text: text(`{"armed":true}`)},
		{I: 4, Op: "advance", Now: T + 4999},
		{I: 5, Op: "call", Tool: "now", Text: now(T + 4999)},
		{I: 6, Op: "logs"},
		{I: 7, Op: "advance", Now: T + 5000, Fetched: []string{"feed:l"}, TimersFired: 1},
		{I: 8, Op: "logs", Lines: []ExpectedLog{
			{Stream: "error", Text: "plain line on stderr"},
			{Stream: "info", Text: `{"event":"feed_recovered","feed":"l","heldForMs":5000,"timestamp":"other"}`},
		}},
		{I: 9, Op: "call", Tool: "now", Text: now(T + 5000)},
		{I: 10, Op: "corpus", Now: T + 5000},
		{I: 11, Op: "advance", Now: T + 65000},
		{I: 12, Op: "call", Tool: "now", Text: now(T + 65000)},
		{I: 13, Op: "logs"},
	}
	return &Case{Name: "mini", Steps: steps, Expected: expected}
}

func runMini(t *testing.T, c *Case, opt Options) *Report {
	t.Helper()
	var report *Report
	synctest.Test(t, func(t *testing.T) {
		h := NewHarness(t)
		report = Run(t, library, c, h, func() tools.Caller {
			// The first corpus is already active and the clock set when the server is built.
			if got, want := h.Env.NowMs(), h.Transport.Active().CapturedAtMs; got != want {
				t.Errorf("clock at construction = %d, want the capture time %d", got, want)
			}
			feed, _ := h.Transport.Active().ByKey("feed:l")
			return &miniServer{e: h.Env, feedURL: feed.URL}
		}, opt)
	})
	return report
}

// The clock starts at the corpus's capture time, advances exactly as scripted, timers fire at
// their own time (not at 4999 ms, at 5000 ms), and their request and log line are seen.
func TestRunnerClockAndTimers(t *testing.T) {
	report := runMini(t, miniCase(t), DefaultOptions())
	if report.Failed() || report.Calls != 5 || report.Compared != 5 {
		report.Write(t)
		t.Fatalf("%s", report.Summary())
	}
	if got := report.ByTag["mini.arm"]; got == nil || got.Compared != 1 {
		t.Errorf("tally for tag mini.arm = %+v", got)
	}

	// The same script with what a wrong server would be compared against.
	c := miniCase(t)
	c.Expected[5].Text = text(fmt.Sprintf(`{"now":%d}`, c.Expected[4].Now+1)) // answer 1 ms off
	c.Expected[6].Lines = c.Expected[8].Lines                                 // the event expected before the timer is due
	c.Expected[7].Fetched = nil                                               // no request expected
	c.Expected[8].Lines = nil
	opt := DefaultOptions()
	opt.MaxMismatches = 0
	report = runMini(t, c, opt)
	var kinds []string
	for _, m := range report.Mismatches {
		kinds = append(kinds, fmt.Sprintf("%d:%s", m.Step, m.Kind))
	}
	if want := []string{"5:text", "6:logs", "7:fetch", "8:logs"}; !reflect.DeepEqual(kinds, want) {
		report.Write(t)
		t.Errorf("mismatches = %v, want %v", kinds, want)
	}
	for _, m := range report.Mismatches {
		switch m.Step {
		case 6:
			if !strings.HasPrefix(m.Detail, "feed event 1 of 1 is missing: want {") {
				t.Errorf("step 6: %s", m.Detail)
			}
		case 7:
			if !strings.HasSuffix(m.Detail, "feed:l: 0/1") {
				t.Errorf("step 7: %s", m.Detail)
			}
		case 8:
			if !strings.HasPrefix(m.Detail, "unexpected feed event 1 (reference logged 0): got {") {
				t.Errorf("step 8: %s", m.Detail)
			}
		}
	}
}

// Fields named in LogIgnore are left out of the comparison; any other field counts.
func TestRunnerLogFields(t *testing.T) {
	c := miniCase(t)
	c.Expected[8].Lines[1].Text = `{"event":"feed_recovered","feed":"l","heldForMs":4000,"timestamp":"other"}`
	report := runMini(t, c, DefaultOptions())
	if len(report.Mismatches) != 1 || report.Mismatches[0].Kind != "logs" ||
		report.Mismatches[0].Detail != `feed event 1: want {"event":"feed_recovered","feed":"l","heldForMs":4000}, got {"event":"feed_recovered","feed":"l","heldForMs":5000}` {
		report.Write(t)
		t.Errorf("want one logs mismatch on heldForMs")
	}
	opt := DefaultOptions()
	opt.LogIgnore = []string{"timestamp", "heldForMs"}
	if report = runMini(t, c, opt); report.Failed() {
		report.Write(t)
	}
	opt.LogIgnore = []string{}
	if report = runMini(t, c, opt); len(report.Mismatches) != 1 || !strings.Contains(report.Mismatches[0].Detail, `"timestamp":"volatile"`) {
		report.Write(t)
		t.Errorf("with nothing ignored the timestamp field must be compared")
	}
}

// A handler that waits on time, one that panics and one that fails are each reported and the run goes on.
func TestRunnerMisbehavingHandlers(t *testing.T) {
	c := miniCase(t)
	c.Steps[2].Tool, c.Expected[2].Tool, c.Expected[2].Text = "sleep", "sleep", text(`{"slept":true}`)
	c.Steps[5].Tool, c.Expected[5].Tool = "panic", "panic"
	c.Steps[9].Tool, c.Expected[9].Tool = "nope", "nope"
	opt := DefaultOptions()
	opt.MaxMismatches = 0
	report := runMini(t, c, opt)
	var kinds []string
	for _, m := range report.Mismatches {
		kinds = append(kinds, fmt.Sprintf("%d:%s", m.Step, m.Kind))
	}
	// The sleeping call moved the clock by 2 s; the runner puts it back so later steps still line up.
	if want := []string{"2:clock", "5:panic", "9:error"}; !reflect.DeepEqual(kinds, want) {
		report.Write(t)
		t.Fatalf("mismatches = %v, want %v", kinds, want)
	}
	if !strings.Contains(report.Mismatches[0].Detail, "the clock moved 2000 ms during the call") ||
		!strings.Contains(report.Mismatches[1].Detail, "panic: handler bug") ||
		!strings.Contains(report.Mismatches[2].Detail, `Call returned error "unknown tool nope"`) {
		report.Write(t)
	}
}

func TestOptionsFromEnv(t *testing.T) {
	parse := func(vars map[string]string) (Options, error) {
		return optionsFrom(func(name string) string { return vars[name] })
	}
	opt, err := parse(nil)
	if err != nil || !reflect.DeepEqual(opt, DefaultOptions()) || opt.filtering() {
		t.Errorf("no variables: %+v, %v", opt, err)
	}
	opt, err = parse(map[string]string{
		"DIFFTEST_TOOL": "next_trains, find_station", "DIFFTEST_TAG": "nt.to", "DIFFTEST_STEPS": "100-200", "DIFFTEST_MAX": "0",
		"DIFFTEST_SKIP_INVALID": "1", "DIFFTEST_EXEC_ALL": "true", "DIFFTEST_FETCHES": "0", "DIFFTEST_LOG_IGNORE": "timestamp,sourceAgeMs",
		"DIFFTEST_VERBOSE": "yes",
	})
	want := Options{Tools: []string{"next_trains", "find_station"}, Tags: []string{"nt.to"}, FromStep: 100, ToStep: 200, SkipInvalid: true,
		ExecAll: true, MaxMismatches: 0, Fetches: false, LogIgnore: []string{"timestamp", "sourceAgeMs"}, Verbose: true}
	if err != nil || !reflect.DeepEqual(opt, want) {
		t.Errorf("all variables:\n got  %+v, %v\n want %+v", opt, err, want)
	}
	// Grouping lifts the limit unless one is given.
	if opt, err := parse(map[string]string{"DIFFTEST_GROUP": "1"}); err != nil || !opt.Grouped || opt.MaxMismatches != 0 {
		t.Errorf("DIFFTEST_GROUP=1: %+v, %v", opt, err)
	}
	if opt, err := parse(map[string]string{"DIFFTEST_GROUP": "1", "DIFFTEST_MAX": "7"}); err != nil || opt.MaxMismatches != 7 {
		t.Errorf("DIFFTEST_GROUP=1 DIFFTEST_MAX=7: %+v, %v", opt, err)
	}
	for steps, bounds := range map[string][2]int{"120": {120, 120}, "100-": {100, -1}, "-200": {0, 200}, " 5 - 7 ": {5, 7}} {
		opt, err := parse(map[string]string{"DIFFTEST_STEPS": steps})
		if err != nil || opt.FromStep != bounds[0] || opt.ToStep != bounds[1] {
			t.Errorf("DIFFTEST_STEPS=%q: %d-%d, %v; want %d-%d", steps, opt.FromStep, opt.ToStep, err, bounds[0], bounds[1])
		}
	}
	for name, value := range map[string]string{"DIFFTEST_STEPS": "a-b", "DIFFTEST_MAX": "-1", "DIFFTEST_FETCHES": "maybe", "DIFFTEST_EXEC_ALL": "2"} {
		if _, err := parse(map[string]string{name: value}); err == nil {
			t.Errorf("%s=%q was accepted", name, value)
		}
	}

	no := false
	opt = DefaultOptions()
	opt.Tools, opt.Tags, opt.FromStep, opt.ToStep, opt.SkipInvalid = []string{"next_trains"}, []string{"nt.to", "edge"}, 10, 20, true
	for _, tc := range []struct {
		i    int
		step Step
		want bool
	}{
		{10, Step{Tool: "next_trains", Tag: "nt.to.ids"}, true},
		{20, Step{Tool: "next_trains", Tag: "edge.empty"}, true},
		{9, Step{Tool: "next_trains", Tag: "nt.to.ids"}, false},
		{21, Step{Tool: "next_trains", Tag: "nt.to.ids"}, false},
		{15, Step{Tool: "find_station", Tag: "edge.empty"}, false},
		{15, Step{Tool: "next_trains", Tag: "nt.limit"}, false},
		{15, Step{Tool: "next_trains", Tag: "edge.null_args", Valid: &no}, false},
	} {
		if got := opt.selected(tc.i, tc.step); got != tc.want {
			t.Errorf("selected(%d, %+v) = %v", tc.i, tc.step, got)
		}
	}
}

func TestMultisetDiff(t *testing.T) {
	for _, tc := range []struct {
		want, got []string
		diff      string
	}{
		{nil, nil, ""},
		{[]string{"a", "b", "a"}, []string{"a", "a", "b"}, ""},
		{[]string{"a", "b"}, []string{"a"}, "b: 1/0"},
		{[]string{"a"}, []string{"a", "a", "c"}, "a: 1/2, c: 0/1"},
	} {
		if got := multisetDiff(tc.want, tc.got); got != tc.diff {
			t.Errorf("multisetDiff(%v, %v) = %q, want %q", tc.want, tc.got, got, tc.diff)
		}
	}
}

// Only feed_ events are compared; other lines are reported for information when they differ.
func TestCompareLogs(t *testing.T) {
	want := []ExpectedLog{
		{"error", "Failed to fetch feed ace: HTTP 503: Service Unavailable"},
		{"info", `{"event":"feed_drop_detected","feed":"1234567s","before":{"3":20},"after":{},"protected":true,"sourceAgeMs":36865}`},
		{"log", `{"event":"gtfs_refreshed","timestamp":"2026-12-28T06:38:22.865Z"}`},
		{"info", `{"event":"feed_recovered","feed":"1234567s","heldForMs":5000,"sourceAgeMs":0}`},
	}
	same := []LogLine{
		{"err", "Failed to fetch feed ace: HTTP 503 Service Unavailable"}, // worded differently: information only
		{"out", `{"sourceAgeMs":36865,"protected":true,"after":{},"before":{"3":20},"feed":"1234567s","event":"feed_drop_detected"}`},
		{"out", `{"event":"feed_recovered","feed":"1234567s","heldForMs":5000,"sourceAgeMs":0}`},
	}
	diff, info := compareLogs(want, same, DefaultOptions())
	if diff != "" {
		t.Errorf("same events in another key order: %s", diff)
	}
	if len(info) != 3 {
		t.Errorf("information lines = %q, want the 2 reference server and 1 Go lines that are not feed events", info)
	}

	swapped := []LogLine{same[2], same[1]}
	if diff, _ := compareLogs(want, swapped, DefaultOptions()); !strings.HasPrefix(diff, "feed event 1: want ") {
		t.Errorf("events in another order: %q", diff)
	}
	if diff, _ := compareLogs(want, same[:2], DefaultOptions()); !strings.HasPrefix(diff, "feed event 2 of 2 is missing") {
		t.Errorf("missing event: %q", diff)
	}
	number := []LogLine{same[1], {"out", `{"event":"feed_recovered","feed":"1234567s","heldForMs":5000.0,"sourceAgeMs":0}`}}
	if diff, _ := compareLogs(want, number, DefaultOptions()); !strings.HasPrefix(diff, "feed event 2: want ") {
		t.Errorf("5000.0 for 5000: %q", diff)
	}
	if diff, info := compareLogs(nil, nil, DefaultOptions()); diff != "" || info != nil {
		t.Errorf("nothing logged: %q %q", diff, info)
	}
}
