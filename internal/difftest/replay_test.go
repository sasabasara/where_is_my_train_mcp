package difftest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"whereismytrain/internal/tools"
)

// replayCaller stands in for the Go server until it exists: it answers each call with what the
// TypeScript server answered, makes the same upstream requests through the harness and writes the
// same log lines. Run against it, the runner must find nothing to report; with a corruption it
// must report exactly that.
type replayCaller struct {
	t testing.TB
	h *Harness
	c *Case
	// step is the index of the call being made (Options.beforeCall).
	step int
	// done: timer-driven requests of advance steps before this index have been replayed.
	done int
	// logged is the index of the logs step whose lines have already been written.
	logged int
	// corrupt may change the answer of a step; corruptLog a log line.
	corrupt    func(step int, res tools.Result, err error) (tools.Result, error)
	corruptLog func(text string) string
}

func newReplay(t testing.TB, h *Harness, c *Case, opt *Options) *replayCaller {
	r := &replayCaller{t: t, h: h, c: c, logged: -1}
	opt.beforeCall = func(step int) { r.step = step }
	return r
}

func (r *replayCaller) Call(ctx context.Context, name string, args json.RawMessage) (tools.Result, error) {
	i := r.step
	step, exp := r.c.Steps[i], r.c.Expected[i]
	wantArgs := step.Args
	if len(wantArgs) == 0 {
		wantArgs = json.RawMessage("{}")
	}
	if step.Op != "call" || step.Tool != name || !bytes.Equal(args, wantArgs) {
		r.t.Fatalf("replay: step %d is %s %s %s, runner called %s %s", i, step.Op, step.Tool, step.Args, name, args)
	}

	// Requests the server made from timers while the clock advanced (the feed retry) are made
	// now: the same window between clock changes, which is what the runner compares.
	for ; r.done < i; r.done++ {
		if r.c.Steps[r.done].Op == "advance" {
			r.fetch(ctx, r.c.Expected[r.done].Fetched)
		}
	}
	r.done = i + 1
	r.fetch(ctx, exp.Fetched)

	// Everything the server logged up to the next logs step, written on the first call after the
	// previous one.
	for j := i + 1; j < len(r.c.Steps); j++ {
		if r.c.Steps[j].Op != "logs" {
			continue
		}
		if j != r.logged {
			r.logged = j
			for _, line := range r.c.Expected[j].Lines {
				text := line.Text
				if r.corruptLog != nil {
					text = r.corruptLog(text)
				}
				if line.Stream == "error" || line.Stream == "warn" {
					r.h.Env.Log.ErrLine(text)
				} else {
					r.h.Env.Log.Line(text)
				}
			}
		}
		break
	}

	var res tools.Result
	var err error
	if exp.Threw != nil {
		err = errors.New(*exp.Threw)
	} else {
		res = tools.Result{Text: *exp.Text, IsError: exp.IsError}
	}
	if r.corrupt != nil {
		res, err = r.corrupt(i, res, err)
	}
	return res, err
}

func (r *replayCaller) fetch(ctx context.Context, keys []string) {
	for _, key := range keys {
		rec, ok := r.h.Transport.Active().ByKey(key)
		if !ok {
			r.t.Fatalf("replay: corpus %s has no %s", r.h.Transport.Active().Name, key)
		}
		r.get(ctx, rec.URL, rec)
	}
}

func (r *replayCaller) get(ctx context.Context, url string, rec *Recorded) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	resp, err := r.h.Env.HTTP.Do(req)
	if err != nil {
		if rec != nil {
			r.t.Errorf("replay: GET %s: %v", url, err)
		}
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if rec != nil && (err != nil || resp.StatusCode != rec.Status || !bytes.Equal(body, rec.Body)) {
		r.t.Errorf("replay: GET %s: status %d, %d bytes, err %v; recorded status %d, %d bytes", url, resp.StatusCode, len(body), err, rec.Status, len(rec.Body))
	}
}

// runReplay runs one script against the replay inside its own bubble.
func runReplay(t *testing.T, name string, opt Options, prepare func(r *replayCaller)) *Report {
	t.Helper()
	c := loadCase(t, name)
	var report *Report
	synctest.Test(t, func(t *testing.T) {
		h := NewHarness(t)
		replay := newReplay(t, h, c, &opt)
		if prepare != nil {
			prepare(replay)
		}
		report = Run(t, library, c, h, func() tools.Caller { return replay }, opt)
	})
	if report == nil {
		t.Fatal("the run did not finish")
	}
	return report
}

// TestReplay runs every script against a caller that replays the TypeScript server's answers,
// requests and logs. It proves the rig itself: scripts and expected files line up, the corpora
// answer every request the oracle made, the fake clock follows the oracle's through every
// advance, and a faithful server yields no mismatch of any kind.
func TestReplay(t *testing.T) {
	opt := DefaultOptions()
	opt.MaxMismatches = 5
	totalCalls := 0
	for _, name := range caseNames(t) {
		t.Run(name, func(t *testing.T) {
			report := runReplay(t, name, opt, nil)
			if report.Failed() {
				report.Write(t)
			}
			c := loadCase(t, name)
			if report.Calls != c.Calls() || report.Compared != report.Calls || report.Skipped != 0 || report.Stopped {
				t.Errorf("%s", report.Summary())
			}
			totalCalls += report.Compared
		})
	}
	t.Logf("%d scripts, %d calls replayed and compared", len(caseNames(t)), totalCalls)
}

// The filters select what is compared; the summary counts by tool.
func TestReplayFilters(t *testing.T) {
	c := loadCase(t, "drop-recover")
	count := func(keep func(i int, s Step) bool) int {
		n := 0
		for i, s := range c.Steps {
			if s.Op == "call" && keep(i, s) {
				n++
			}
		}
		return n
	}

	opt := DefaultOptions()
	opt.Tools = []string{"service_status", "service_disruptions"}
	report := runReplay(t, "drop-recover", opt, nil)
	want := count(func(_ int, s Step) bool { return s.Tool != "next_trains" })
	if report.Failed() || report.Compared != want || report.Skipped != report.Calls-want || report.ByTool["next_trains"] != nil {
		report.Write(t)
		t.Errorf("tool filter: compared %d, want %d", report.Compared, want)
	}

	opt = DefaultOptions()
	opt.FromStep, opt.ToStep = 26, 45
	report = runReplay(t, "drop-recover", opt, nil)
	want = count(func(i int, _ Step) bool { return i >= 26 && i <= 45 })
	if report.Failed() || report.Compared != want {
		report.Write(t)
		t.Errorf("step filter: compared %d, want %d", report.Compared, want)
	}

	// With ExecAll the excluded calls still run, so upstream requests and logs stay comparable.
	opt.ExecAll = true
	report = runReplay(t, "drop-recover", opt, nil)
	if report.Failed() || report.Compared != want || report.Skipped != report.Calls-want {
		report.Write(t)
		t.Errorf("step filter with ExecAll: compared %d, want %d", report.Compared, want)
	}

	// Tags and schema validity, on the generated script (only its calls carry them).
	main := loadCase(t, "main-A")
	edge, edgeValid, same := 0, 0, 0
	for _, s := range main.Steps {
		switch {
		case strings.HasPrefix(s.Tag, "edge."):
			edge++
			if s.SchemaValid() {
				edgeValid++
			}
		case strings.HasPrefix(s.Tag, "nt.to.same_"), s.Tag == "warmup":
			same++
		}
	}
	if edge == 0 || edgeValid == 0 || edgeValid == edge || same < 10 {
		t.Fatalf("main-A has %d edge.* calls (%d valid for the MCP schema) and %d warmup/nt.to.same_* calls", edge, edgeValid, same)
	}
	opt = DefaultOptions()
	opt.Tags = []string{"edge."}
	report = runReplay(t, "main-A", opt, nil)
	if report.Failed() || report.Compared != edge {
		report.Write(t)
		t.Errorf("tag filter: compared %d, want %d", report.Compared, edge)
	}
	opt.SkipInvalid = true
	report = runReplay(t, "main-A", opt, nil)
	if report.Failed() || report.Compared != edgeValid {
		report.Write(t)
		t.Errorf("tag filter with SkipInvalid: compared %d, want %d", report.Compared, edgeValid)
	}
	opt = DefaultOptions()
	opt.Tags = []string{"nt.to.same_", "warmup"}
	report = runReplay(t, "main-A", opt, nil)
	if report.Failed() || report.Compared != same || report.ByTag["nt.to.same_station"] == nil {
		report.Write(t)
		t.Errorf("two tag prefixes: compared %d, want %d", report.Compared, same)
	}
}

// TestMismatchReport corrupts single answers of a replayed scenario and checks that each
// corruption is reported at its step, as the right kind, with the JSON path and both values.
// Run with -v to see what a failing TestCorpus prints.
func TestMismatchReport(t *testing.T) {
	c := loadCase(t, "drop-recover")
	stepOf := func(tool, args string, nth int) int {
		for i, s := range c.Steps {
			if s.Op == "call" && s.Tool == tool && string(s.Args) == args {
				if nth == 0 {
					return i
				}
				nth--
			}
		}
		t.Fatalf("drop-recover has no call %s %s", tool, args)
		return -1
	}
	minutes := regexp.MustCompile(`"minutesAway":(\d+)`)
	replace := func(text, old, new string) string {
		if !strings.Contains(text, old) {
			t.Fatalf("corruption target %q not in the answer", old)
		}
		return strings.Replace(text, old, new, 1)
	}
	var (
		sMinutes  = stepOf("next_trains", `{"stop_id":"234"}`, 0)
		sIsError  = stepOf("next_trains", `{"stop_id":"250","limit":10}`, 0)
		sError    = stepOf("next_trains", `{"stop_id":"401"}`, 0)
		sNumber   = stepOf("next_trains", `{"stop_id":"120","line":"3","to_stop_id":"127"}`, 0)
		sNotJSON  = stepOf("next_trains", `{"stop_id":"127","line":"1"}`, 0)
		sClock    = stepOf("next_trains", `{"stop_id":"119"}`, 0)
		sFetch    = stepOf("next_trains", `{"stop_id":"L08"}`, 0)
		sUpstream = stepOf("next_trains", `{"stop_id":"G22"}`, 0)
		sOrder    = stepOf("service_status", `{"line":"3"}`, 0)
		sEscape   = stepOf("service_disruptions", `{"line":"3"}`, 0)
		sDropped  = stepOf("next_trains", `{"stop_id":"234","line":"3"}`, 1)
	)
	sLogs := -1
	for i, s := range c.Steps {
		if s.Op == "logs" && len(c.Expected[i].Lines) > 0 {
			sLogs = i
			break
		}
	}

	opt := DefaultOptions()
	opt.MaxMismatches = 0
	report := runReplay(t, "drop-recover", opt, func(r *replayCaller) {
		r.corrupt = func(step int, res tools.Result, err error) (tools.Result, error) {
			switch step {
			case sMinutes: // one number off
				m := minutes.FindStringSubmatch(res.Text)
				n, _ := strconv.Atoi(m[1])
				res.Text = replace(res.Text, m[0], fmt.Sprintf(`"minutesAway":%d`, n+1))
			case sIsError:
				res.IsError = true
			case sError:
				return tools.Result{}, errors.New("feeds: not implemented")
			case sNumber: // the same number, spelled differently
				res.Text = replace(res.Text, `"count":5`, `"count":5.0`)
			case sNotJSON:
				res.Text = "Train arrival data temporarily unavailable. Please try again later."
			case sClock:
				time.Sleep(250 * time.Millisecond)
			case sFetch: // one request more than the TypeScript server made
				alerts, _ := r.h.Transport.Active().ByKey("alerts")
				r.get(context.Background(), alerts.URL, alerts)
			case sUpstream: // a URL the TypeScript server never asks for
				r.get(context.Background(), "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct/gtfs-g", nil)
			case sOrder: // same keys and values, different order
				res.Text = replace(res.Text, `"line":"3","activeTrips":20`, `"activeTrips":20,"line":"3"`)
			case sEscape: // same JSON value, different bytes
				res.Text = replace(res.Text, "\U0001F5D3", `\ud83d\uddd3`)
			case sDropped: // the held trains missing during the partial snapshot
				res.Text = regexp.MustCompile(`"arrivals":\[.*\],"count":5`).ReplaceAllString(res.Text, `"arrivals":[],"count":0`)
			}
			return res, err
		}
		r.corruptLog = func(text string) string { return strings.Replace(text, `"3":20`, `"3":19`, 1) }
	})

	t.Logf("what TestCorpus prints for these corruptions:\n%s", func() string {
		var b strings.Builder
		for _, m := range report.Mismatches {
			b.WriteString(m.String() + "\n")
		}
		return b.String() + report.Summary()
	}())

	type expectation struct {
		step         int
		kind, detail string
	}
	wants := []expectation{
		{sMinutes, "text", `$.data.arrivals[0].minutesAway: want 2, got 3`},
		{sIsError, "isError", `want isError=false, got true`},
		{sError, "error", `Call returned error "feeds: not implemented"; want isError=false text "{\"status\":\"success\"`},
		{sNumber, "text", `$.data.count: want 5, got 5.0`},
		{sNotJSON, "text", `got text is not JSON (`},
		{sClock, "clock", `the clock moved 250 ms during the call`},
		{sUpstream, "upstream", `request that no corpus answers: GET https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct/gtfs-g (not in corpus A)`},
		{sOrder, "text", `$.data: key order differs: want [line activeTrips activeAlerts topAlerts unavailableFeeds staleFeeds], got [activeTrips line activeAlerts topAlerts unavailableFeeds staleFeeds]`},
		{sEscape, "text", `the JSON values are equal but the text is not (escaping, number spelling or whitespace); first difference at byte `},
		{sDropped, "text", `$.data.arrivals: want 5 elements, got 0; first missing is [0] = {"line":"3","direction":"Manhattan"`},
		{sLogs, "logs", `feed event 1: want {"after":{"1":32,"2":32,"5":19,"6":31,"7":29,"GS":14},"before":{"1":32,"2":32,"3":20,`},
		{0, "fetch", `upstream requests during steps 0-`},
	}
	for _, want := range wants {
		found := false
		for _, m := range report.Mismatches {
			if m.Step == want.step && m.Kind == want.kind && strings.Contains(m.Detail, want.detail) {
				found = true
			}
		}
		if !found {
			t.Errorf("no %q mismatch at step %d containing %q", want.kind, want.step, want.detail)
		}
	}
	if len(report.Mismatches) != len(wants) {
		t.Errorf("%d mismatches reported, want %d", len(report.Mismatches), len(wants))
	}
	if got := report.ByTool["next_trains"]; got == nil || got.Mismatched != 8 {
		t.Errorf("next_trains tally = %+v, want 8 mismatched", got)
	}
	for _, m := range report.Mismatches {
		if len(m.String()) > 1200 {
			t.Errorf("mismatch report of %d bytes at step %d: reports must stay short", len(m.String()), m.Step)
		}
	}

	// The fetch mismatch names the key and both counts.
	for _, m := range report.Mismatches {
		if m.Kind == "fetch" && !strings.HasSuffix(m.Detail, "alerts: 1/2") {
			t.Errorf("fetch mismatch = %s", m.Detail)
		}
	}

	// A limit stops the script early.
	opt.MaxMismatches = 3
	limited := runReplay(t, "drop-recover", opt, func(r *replayCaller) {
		r.corrupt = func(step int, res tools.Result, err error) (tools.Result, error) {
			res.IsError = !res.IsError
			return res, err
		}
	})
	if !limited.Stopped || len(limited.Mismatches) != 3 || limited.Compared != 3 {
		t.Errorf("with a limit of 3: %s", limited.Summary())
	}
}

// With thousands of answers wrong for a few reasons, the grouped report names the reasons.
func TestGroupedReport(t *testing.T) {
	minutes := regexp.MustCompile(`"minutesAway":(\d+)`)
	opt := DefaultOptions()
	opt.Grouped, opt.MaxMismatches = true, 0
	opt.Tags = []string{"warmup", "nt.limit", "nt.direction.terminal", "fs.alias", "fs.number"} // a few hundred calls are enough
	report := runReplay(t, "main-A", opt, func(r *replayCaller) {
		r.corrupt = func(step int, res tools.Result, err error) (tools.Result, error) {
			switch r.c.Steps[step].Tool {
			case "next_trains": // every minutesAway one too high
				res.Text = minutes.ReplaceAllStringFunc(res.Text, func(m string) string {
					n, _ := strconv.Atoi(strings.TrimPrefix(m, `"minutesAway":`))
					return fmt.Sprintf(`"minutesAway":%d`, n+1)
				})
			case "find_station": // a field missing everywhere
				res.Text = strings.Replace(res.Text, `,"source":"MTA data feeds; may not be real time"`, "", 1)
			}
			return res, err
		}
	})
	groups := report.Groups()
	// Each answer is reported once, at its first difference: two causes, two groups.
	if len(groups) != 2 {
		for _, g := range groups {
			t.Logf("%dx %s %s at %s", g.Count, g.Tool, g.Kind, g.Where)
		}
		t.Fatalf("%d groups, want 2 (next_trains minutesAway, find_station metadata)", len(groups))
	}
	c := loadCase(t, "main-A")
	finds, arrivals := 0, 0
	for i, s := range c.Steps {
		if s.Op != "call" || !opt.selected(i, s) {
			continue
		}
		switch s.Tool {
		case "find_station":
			finds++
		case "next_trains":
			if strings.Contains(*c.Expected[i].Text, `"minutesAway":`) {
				arrivals++
			}
		}
	}
	want := map[string]bool{
		"next_trains text $.data.arrivals[*].minutesAway": true,
		"find_station text $.metadata":                    true,
	}
	for _, g := range groups {
		key := g.Tool + " " + g.Kind + " " + g.Where
		if !want[key] {
			t.Errorf("unexpected group %dx %s", g.Count, key)
		}
		if g.Tool == "find_station" && g.Count != finds {
			t.Errorf("find_station group counts %d, want all %d calls", g.Count, finds)
		}
	}
	if groups[0].Where != "$.data.arrivals[*].minutesAway" || groups[0].Count != arrivals || arrivals < 200 || finds < 50 {
		t.Errorf("largest group = %dx %s, want the %d next_trains answers with arrivals (and %d find_station calls)", groups[0].Count, groups[0].Where, arrivals, finds)
	}
	t.Logf("grouped report of %d mismatches:", len(report.Mismatches))
	for _, g := range groups {
		t.Logf("%dx %s %s at %s\n  e.g. %s", g.Count, g.Tool, g.Kind, g.Where, g.Example.String())
	}
}

// Where the TypeScript handler threw, Call must return an error; any error will do.
func TestThrowingHandlers(t *testing.T) {
	c := loadCase(t, "fault-startup-gtfs")
	threw := -1
	for i, exp := range c.Expected {
		if exp.Threw != nil {
			threw = i
			break
		}
	}
	if threw < 0 {
		t.Fatal("fault-startup-gtfs has no step where the handler threw")
	}
	opt := DefaultOptions()
	opt.MaxMismatches = 0
	report := runReplay(t, "fault-startup-gtfs", opt, func(r *replayCaller) {
		r.corrupt = func(step int, res tools.Result, err error) (tools.Result, error) {
			switch {
			case step == threw:
				return tools.Result{Text: `{"status":"error"}`, IsError: true}, nil
			case err != nil:
				return res, errors.New("another message")
			}
			return res, err
		}
	})
	if len(report.Mismatches) != 1 || report.Mismatches[0].Step != threw || report.Mismatches[0].Kind != "no-error" ||
		!strings.Contains(report.Mismatches[0].Detail, `the TypeScript handler threw "GTFS data loading failed"`) {
		report.Write(t)
		t.Errorf("want exactly one no-error mismatch at step %d", threw)
	}
}
