package difftest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"whereismytrain/internal/tools"
)

// Options narrow what a run executes and compares. The zero value is not useful: start from
// DefaultOptions or OptionsFromEnv.
type Options struct {
	// Tools: only calls to these tools. Empty means all.
	Tools []string
	// Tags: only calls whose tag starts with one of these. Empty means all.
	Tags []string
	// FromStep and ToStep bound the call steps by index, inclusive. ToStep < 0 means no upper bound.
	FromStep, ToStep int
	// SkipInvalid leaves out calls whose arguments the MCP input schema rejects.
	SkipInvalid bool
	// ExecAll runs the calls that the filters above exclude anyway, without comparing them, so the
	// server goes through exactly the states it did under the oracle. Without it, excluded calls
	// are not made at all: quicker, and tools that do not exist yet are never called, but in a
	// scenario a skipped call can change when data is fetched.
	ExecAll bool
	// MaxMismatches stops a script after this many mismatches. 0 means no limit.
	MaxMismatches int
	// Fetches compares the upstream requests made between two clock changes with the oracle's
	// (as multisets of corpus keys). Like the logs, they are not compared when filters exclude
	// calls without ExecAll: the server then has not been through the same states.
	Fetches bool
	// LogIgnore lists the fields left out when feed_ log events are compared.
	LogIgnore []string
	// Verbose reports notes and every log line that is not compared.
	Verbose bool
	// Grouped reports mismatches by cause instead of one by one: per tool, kind and JSON path
	// (array indexes folded), with a count and one example. For the first runs of a new handler,
	// when thousands of answers differ for a handful of reasons.
	Grouped bool
	// Update collects the answers that differ (Report.Updates) instead of reporting them as
	// mismatches, for WriteUpdates. Anything else that differs is still a mismatch.
	Update bool

	// beforeCall is told the index of each call step just before the call is made, afterCall is
	// given what the call returned (this package's own tests).
	beforeCall func(step int)
	afterCall  func(step int, res tools.Result, err error)
}

// DefaultOptions compares everything and stops a script after 20 mismatches.
func DefaultOptions() Options {
	return Options{ToStep: -1, MaxMismatches: 20, Fetches: true, LogIgnore: []string{"timestamp"}}
}

// OptionsFromEnv reads the DIFFTEST_* environment variables:
//
//	DIFFTEST_TOOL=next_trains,find_station   only these tools
//	DIFFTEST_TAG=nt.to,edge                  only calls whose tag has one of these prefixes
//	DIFFTEST_STEPS=120 | 100-200 | 100- | -200   only call steps in this range of indexes
//	DIFFTEST_SKIP_INVALID=1                  skip calls the MCP input schema would reject
//	DIFFTEST_EXEC_ALL=1                      still run the calls excluded above, uncompared: the server
//	                                         then goes through the same states as under the oracle, and
//	                                         logs and upstream requests are compared too
//	DIFFTEST_MAX=50                          stop a script after this many mismatches (default 20, 0 = all)
//	DIFFTEST_FETCHES=0                       do not compare upstream requests
//	DIFFTEST_LOG_IGNORE=timestamp,sourceAgeMs   fields ignored in feed_ log events (default timestamp)
//	DIFFTEST_VERBOSE=1                       print notes and uncompared log lines
//	DIFFTEST_GROUP=1                         report mismatches grouped by tool, kind and JSON path with
//	                                         counts and one example each; no limit unless DIFFTEST_MAX is set
//	DIFFTEST_UPDATE=1                        replace the expected answers that differ with the Go server's (see
//	                                         the package documentation); only for whole scripts, so not together
//	                                         with a filter or DIFFTEST_FETCHES=0
func OptionsFromEnv() (Options, error) {
	return optionsFrom(os.Getenv)
}

func optionsFrom(getenv func(string) string) (Options, error) {
	opt := DefaultOptions()
	list := func(name string) []string {
		var out []string
		for _, part := range strings.Split(getenv(name), ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
		return out
	}
	flag := func(name string, fallback bool) (bool, error) {
		switch strings.ToLower(strings.TrimSpace(getenv(name))) {
		case "":
			return fallback, nil
		case "1", "true", "yes", "on":
			return true, nil
		case "0", "false", "no", "off":
			return false, nil
		}
		return false, fmt.Errorf("%s=%q: want 1 or 0", name, getenv(name))
	}
	opt.Tools = list("DIFFTEST_TOOL")
	opt.Tags = list("DIFFTEST_TAG")
	if ignore := list("DIFFTEST_LOG_IGNORE"); ignore != nil {
		opt.LogIgnore = ignore
	}
	if steps := strings.TrimSpace(getenv("DIFFTEST_STEPS")); steps != "" {
		from, to, isRange := strings.Cut(steps, "-")
		var err error
		if from = strings.TrimSpace(from); from != "" {
			if opt.FromStep, err = strconv.Atoi(from); err != nil {
				return opt, fmt.Errorf("DIFFTEST_STEPS=%q: want N, N-M, N- or -M", steps)
			}
		}
		switch to = strings.TrimSpace(to); {
		case !isRange:
			opt.ToStep = opt.FromStep
		case to != "":
			if opt.ToStep, err = strconv.Atoi(to); err != nil {
				return opt, fmt.Errorf("DIFFTEST_STEPS=%q: want N, N-M, N- or -M", steps)
			}
		}
	}
	if max := strings.TrimSpace(getenv("DIFFTEST_MAX")); max != "" {
		n, err := strconv.Atoi(max)
		if err != nil || n < 0 {
			return opt, fmt.Errorf("DIFFTEST_MAX=%q: want a number, 0 for no limit", max)
		}
		opt.MaxMismatches = n
	}
	var err error
	if opt.SkipInvalid, err = flag("DIFFTEST_SKIP_INVALID", false); err != nil {
		return opt, err
	}
	if opt.ExecAll, err = flag("DIFFTEST_EXEC_ALL", false); err != nil {
		return opt, err
	}
	if opt.Fetches, err = flag("DIFFTEST_FETCHES", true); err != nil {
		return opt, err
	}
	if opt.Verbose, err = flag("DIFFTEST_VERBOSE", false); err != nil {
		return opt, err
	}
	if opt.Grouped, err = flag("DIFFTEST_GROUP", false); err != nil {
		return opt, err
	}
	if opt.Update, err = flag("DIFFTEST_UPDATE", false); err != nil {
		return opt, err
	}
	if opt.Update && (opt.filtering() || !opt.Fetches) {
		return opt, fmt.Errorf("DIFFTEST_UPDATE needs whole scripts with everything compared: unset the DIFFTEST_* filters and DIFFTEST_FETCHES")
	}
	if opt.Grouped && strings.TrimSpace(getenv("DIFFTEST_MAX")) == "" {
		opt.MaxMismatches = 0
	}
	return opt, nil
}

// filtering reports whether any option excludes calls.
func (o Options) filtering() bool {
	return len(o.Tools) > 0 || len(o.Tags) > 0 || o.FromStep > 0 || o.ToStep >= 0 || o.SkipInvalid
}

// selected reports whether the call at index i is compared.
func (o Options) selected(i int, step Step) bool {
	if i < o.FromStep || (o.ToStep >= 0 && i > o.ToStep) {
		return false
	}
	if o.SkipInvalid && !step.SchemaValid() {
		return false
	}
	if len(o.Tools) > 0 {
		if _, ok := indexOf(o.Tools, step.Tool); !ok {
			return false
		}
	}
	if len(o.Tags) > 0 {
		match := false
		for _, prefix := range o.Tags {
			match = match || strings.HasPrefix(step.Tag, prefix)
		}
		return match
	}
	return true
}

// Mismatch is one difference between the Go server and the reference server.
type Mismatch struct {
	// Step is the index of the script step (the line number in the script file minus one).
	Step int
	// Kind is "text" (the answer differs), "isError", "error" (Go returned an error where the
	// reference server answered), "no-error" (the reference server threw, Go answered), "panic",
	// "clock", "logs", "fetch" (different upstream requests) or "upstream" (a request no corpus can
	// answer).
	Kind   string
	Tool   string
	Tag    string
	Args   string
	Detail string
}

func (m Mismatch) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "step %d", m.Step)
	if m.Tool != "" {
		fmt.Fprintf(&b, " %s %s", m.Tool, clip(m.Args, 300))
	}
	if m.Tag != "" {
		fmt.Fprintf(&b, " [%s]", m.Tag)
	}
	fmt.Fprintf(&b, ": %s\n    %s", m.Kind, m.Detail)
	return b.String()
}

// Tally counts compared and mismatched calls.
type Tally struct{ Compared, Mismatched int }

// Report is the outcome of running one script.
type Report struct {
	Case       string
	Steps      int
	Calls      int // call steps reached
	Compared   int
	Skipped    int
	ByTool     map[string]*Tally
	ByTag      map[string]*Tally
	Mismatches []Mismatch
	// Updates are the answers that differ, with Options.Update.
	Updates []Update
	// Stopped is true when the run ended early at step StoppedAt because of Options.MaxMismatches.
	Stopped   bool
	StoppedAt int
	// Info holds notes and uncompared log lines (Options.Verbose) and log differences that are
	// not failures.
	Info []string
	// Grouped is Options.Grouped: Write reports causes instead of single mismatches.
	Grouped bool
}

// Group is a set of mismatches that look like one cause.
type Group struct {
	Tool, Kind string
	// Where is the JSON path of a text mismatch with array indexes folded ("$.data.arrivals[*].line"),
	// or the start of the detail for other kinds.
	Where   string
	Count   int
	Example Mismatch
}

var arrayIndex = regexp.MustCompile(`\[\d+\]`)

// Groups folds the mismatches by tool, kind and place, most frequent first.
func (r *Report) Groups() []Group {
	index := map[string]int{}
	var groups []Group
	for _, m := range r.Mismatches {
		where := m.Detail
		if m.Kind == "text" && strings.HasPrefix(where, "$") {
			where, _, _ = strings.Cut(where, ": ")
			where = arrayIndex.ReplaceAllString(where, "[*]")
		} else {
			where = clip(strings.SplitN(where, "\n", 2)[0], 60)
		}
		key := m.Tool + "\x00" + m.Kind + "\x00" + where
		at, ok := index[key]
		if !ok {
			at = len(groups)
			index[key] = at
			groups = append(groups, Group{Tool: m.Tool, Kind: m.Kind, Where: where, Example: m})
		}
		groups[at].Count++
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].Count > groups[j].Count })
	return groups
}

// Failed reports whether anything differed.
func (r *Report) Failed() bool { return len(r.Mismatches) > 0 }

// Summary is a short table: calls compared and mismatched per tool, and the tags with mismatches.
func (r *Report) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d steps, %d calls: %d compared, %d skipped, %d mismatch(es)", r.Case, r.Steps, r.Calls, r.Compared, r.Skipped, len(r.Mismatches))
	if r.Stopped {
		fmt.Fprintf(&b, "; stopped at step %d (raise DIFFTEST_MAX to go on)", r.StoppedAt)
	}
	names := make([]string, 0, len(r.ByTool))
	for name := range r.ByTool {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		tally := r.ByTool[name]
		fmt.Fprintf(&b, "\n  %-30s %6d compared %6d mismatched", name, tally.Compared, tally.Mismatched)
	}
	var tags []string
	for tag, tally := range r.ByTag {
		if tally.Mismatched > 0 && tag != "-" {
			tags = append(tags, tag)
		}
	}
	sort.Slice(tags, func(i, j int) bool {
		a, c := r.ByTag[tags[i]], r.ByTag[tags[j]]
		if a.Mismatched != c.Mismatched {
			return a.Mismatched > c.Mismatched
		}
		return tags[i] < tags[j]
	})
	if len(tags) > 0 {
		b.WriteString("\n  mismatched/compared by tag:")
		for _, tag := range tags {
			fmt.Fprintf(&b, " %s %d/%d", tag, r.ByTag[tag].Mismatched, r.ByTag[tag].Compared)
		}
	}
	return b.String()
}

// Write reports the outcome on t: one error per mismatch, then the summary.
func (r *Report) Write(t testing.TB) {
	t.Helper()
	for _, line := range r.Info {
		t.Log(line)
	}
	if r.Grouped {
		for _, g := range r.Groups() {
			tool := g.Tool
			if tool == "" {
				tool = "(no call)"
			}
			t.Errorf("%dx %s %s at %s\n  e.g. %s", g.Count, tool, g.Kind, g.Where, g.Example.String())
		}
	} else {
		for _, m := range r.Mismatches {
			t.Error(m.String())
		}
	}
	t.Log(r.Summary())
}

func (r *Report) tally(table map[string]*Tally, key string) *Tally {
	if table[key] == nil {
		table[key] = &Tally{}
	}
	return table[key]
}

// Run executes the script of c against the server that newCaller builds and compares each step
// with the reference server's.
//
// It must be called inside a synctest bubble (testing/synctest.Test), with h created in the same
// bubble: "advance" steps sleep on the bubble's fake clock, which fires the server's timers, and
// after every step Run waits until all the server's goroutines are idle. newCaller is called once,
// after the first corpus step, so by then Env.Now and Env.HTTP already answer; it may call t.Skip.
func Run(t testing.TB, lib *Library, c *Case, h *Harness, newCaller func() tools.Caller, opt Options) *Report {
	t.Helper()
	r := &Report{Case: c.Name, Steps: len(c.Steps), ByTool: map[string]*Tally{}, ByTag: map[string]*Tally{}, Grouped: opt.Grouped}
	add := func(m Mismatch) { r.Mismatches = append(r.Mismatches, m) }
	limited := opt.MaxMismatches > 0

	// With calls left out the server has not seen what the oracle saw, so only the answers of the
	// calls that are made can be compared, not what was logged or requested along the way.
	exact := !opt.filtering() || opt.ExecAll
	compareFetches := opt.Fetches && exact
	var wantFetched, gotFetched []string
	windowStart := 0
	closeWindow := func(end int) {
		gotFetched = append(gotFetched, h.Transport.TakeRequests()...)
		if compareFetches {
			if d := multisetDiff(wantFetched, gotFetched); d != "" {
				add(Mismatch{Step: windowStart, Kind: "fetch",
					Detail: fmt.Sprintf("upstream requests during steps %d-%d differ (key: reference/Go): %s", windowStart, end, d)})
			}
		}
		wantFetched, gotFetched = nil, nil
	}
	unknownSeen := 0
	checkUpstream := func(i int, step Step) {
		unknown := h.Transport.Unknown()
		for _, u := range unknown[unknownSeen:] {
			add(Mismatch{Step: i, Kind: "upstream", Tool: step.Tool, Tag: step.Tag, Args: string(step.Args),
				Detail: "request that no corpus answers: " + u})
		}
		unknownSeen = len(unknown)
	}

	var caller tools.Caller
	for i, step := range c.Steps {
		exp := c.Expected[i]
		if limited && len(r.Mismatches) >= opt.MaxMismatches {
			r.Stopped, r.StoppedAt = true, i
			break
		}
		switch step.Op {
		case "note":
			if opt.Verbose {
				r.Info = append(r.Info, fmt.Sprintf("step %d note: %s", i, step.Text))
			}

		case "corpus":
			corpus, err := lib.Corpus(step.Name)
			if err != nil {
				t.Fatalf("%s step %d: %v", c.Name, i, err)
			}
			h.Transport.Use(corpus)
			if caller == nil {
				h.SetClock(corpus.CapturedAt())
				if caller = newCaller(); caller == nil {
					t.Fatalf("%s: newCaller returned nil", c.Name)
				}
				synctest.Wait()
			}
			if now := h.NowMs(); now != exp.Now {
				add(Mismatch{Step: i, Kind: "clock", Detail: fmt.Sprintf("at corpus %s the clock is %d, the oracle's was %d", step.Name, now, exp.Now)})
				h.SetClock(time.UnixMilli(exp.Now))
			}

		case "advance":
			if caller == nil {
				t.Fatalf("%s step %d: advance before the first corpus step", c.Name, i)
			}
			closeWindow(i - 1)
			windowStart = i
			// Sleeping in the bubble moves its clock from timer to timer; each timer's work runs to
			// completion before the clock moves on. Wait lets work started exactly at the end finish.
			time.Sleep(time.Duration(step.Ms) * time.Millisecond)
			synctest.Wait()
			wantFetched = append(wantFetched, exp.Fetched...)
			if now := h.NowMs(); now != exp.Now {
				add(Mismatch{Step: i, Kind: "clock", Detail: fmt.Sprintf("after advancing %d ms the clock is %d, the oracle's was %d", step.Ms, now, exp.Now)})
				h.SetClock(time.UnixMilli(exp.Now))
			}
			checkUpstream(i, step)

		case "call":
			if caller == nil {
				t.Fatalf("%s step %d: call before the first corpus step", c.Name, i)
			}
			r.Calls++
			compare := opt.selected(i, step)
			if !compare {
				r.Skipped++
				if !opt.ExecAll {
					continue
				}
			}
			args := step.Args
			if len(args) == 0 {
				args = json.RawMessage("{}")
			}
			if opt.beforeCall != nil {
				opt.beforeCall(i)
			}
			before := h.NowMs()
			res, err, panicked := safeCall(t, caller, step.Tool, args)
			synctest.Wait()
			if opt.afterCall != nil {
				opt.afterCall(i, res, err)
			}
			wantFetched = append(wantFetched, exp.Fetched...)
			mismatch := func(kind, detail string) {
				add(Mismatch{Step: i, Kind: kind, Tool: step.Tool, Tag: step.Tag, Args: string(step.Args), Detail: detail})
			}
			// A moved clock or an unknown upstream request is reported for every call that is made,
			// compared or not: both spoil the steps that follow.
			mismatchesBefore := len(r.Mismatches)
			if after := h.NowMs(); after != before {
				mismatch("clock", fmt.Sprintf("the clock moved %d ms during the call: a handler must not wait on time (the reference handlers never do)", after-before))
				h.SetClock(time.UnixMilli(before))
			}
			checkUpstream(i, step)
			if !compare {
				continue
			}
			r.Compared++
			switch {
			case panicked != "":
				mismatch("panic", panicked)
			case opt.Update:
				if u, changed := answerUpdate(i, exp, res, err); changed {
					r.Updates = append(r.Updates, u)
				}
			case exp.Threw != nil && err == nil:
				mismatch("no-error", fmt.Sprintf("the reference handler threw %q, so Call must return an error; it returned isError=%v text %s",
					*exp.Threw, res.IsError, strconv.Quote(clip(res.Text, diffValueLimit))))
			case exp.Threw != nil:
				// Both failed. The messages are not compared: the MCP layer replaces them.
			case err != nil:
				mismatch("error", fmt.Sprintf("Call returned error %q; want isError=%v text %s", err.Error(), exp.IsError, strconv.Quote(clip(*exp.Text, diffValueLimit))))
			default:
				if res.IsError != exp.IsError {
					mismatch("isError", fmt.Sprintf("want isError=%v, got %v (text %s)", exp.IsError, res.IsError, strconv.Quote(clip(res.Text, diffValueLimit))))
				}
				if d := FirstDiff(*exp.Text, res.Text); d != "" {
					mismatch("text", d)
				}
			}
			toolTally, tagTally := r.tally(r.ByTool, step.Tool), r.tally(r.ByTag, tagOrDash(step.Tag))
			toolTally.Compared++
			tagTally.Compared++
			if len(r.Mismatches) > mismatchesBefore {
				toolTally.Mismatched++
				tagTally.Mismatched++
			}

		case "logs":
			diff, info := compareLogs(exp.Lines, h.Logs.Take(), opt)
			switch {
			case diff != "" && exact:
				add(Mismatch{Step: i, Kind: "logs", Detail: diff})
			case diff != "":
				info = append(info, "not compared because calls are filtered out (DIFFTEST_EXEC_ALL=1 compares): "+diff)
			}
			for _, line := range info {
				r.Info = append(r.Info, fmt.Sprintf("step %d logs: %s", i, line))
			}

		default:
			t.Fatalf("%s step %d: unknown op %q", c.Name, i, step.Op)
		}
	}
	if !r.Stopped {
		closeWindow(len(c.Steps) - 1)
		checkUpstream(len(c.Steps)-1, Step{})
	}
	// Request mismatches are only known when their window closes; put them where they belong.
	sort.SliceStable(r.Mismatches, func(i, j int) bool { return r.Mismatches[i].Step < r.Mismatches[j].Step })
	return r
}

func tagOrDash(tag string) string {
	if tag == "" {
		return "-"
	}
	return tag
}

// safeCall makes one call and turns a panic in the calling goroutine into a description.
func safeCall(t testing.TB, caller tools.Caller, tool string, args json.RawMessage) (res tools.Result, err error, panicked string) {
	defer func() {
		if p := recover(); p != nil {
			stack := strings.Split(string(debug.Stack()), "\n")
			if len(stack) > 24 {
				stack = stack[:24]
			}
			panicked = fmt.Sprintf("panic: %v\n    %s", p, strings.Join(stack, "\n    "))
		}
	}()
	res, err = caller.Call(t.Context(), tool, args)
	return res, err, ""
}

// multisetDiff compares two lists regardless of order. It returns "" when they hold the same
// items the same number of times, else the items whose counts differ as "item: want/got".
func multisetDiff(want, got []string) string {
	counts := map[string][2]int{}
	for _, w := range want {
		c := counts[w]
		c[0]++
		counts[w] = c
	}
	for _, g := range got {
		c := counts[g]
		c[1]++
		counts[g] = c
	}
	var parts []string
	for item, c := range counts {
		if c[0] != c[1] {
			parts = append(parts, fmt.Sprintf("%s: %d/%d", item, c[0], c[1]))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

// feedEvent returns the parsed line when it is a JSON object whose "event" starts with "feed_".
func feedEvent(text string, ignore []string) (map[string]any, bool) {
	if !strings.HasPrefix(text, "{") {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var event map[string]any
	if err := dec.Decode(&event); err != nil {
		return nil, false
	}
	name, _ := event["event"].(string)
	if !strings.HasPrefix(name, "feed_") {
		return nil, false
	}
	for _, field := range ignore {
		delete(event, field)
	}
	return event, true
}

func compactJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// compareLogs compares the feed_ events (the drop-protection log) in order, as parsed JSON
// without the ignored fields. Every other line is only reported: when the two servers logged
// different other lines, and all of them under Options.Verbose.
func compareLogs(want []ExpectedLog, got []LogLine, opt Options) (diff string, info []string) {
	var wantEvents, gotEvents []map[string]any
	wantOther, gotOther := map[string]int{}, map[string]int{}
	for _, line := range want {
		if event, ok := feedEvent(line.Text, opt.LogIgnore); ok {
			wantEvents = append(wantEvents, event)
		} else {
			wantOther[line.Text]++
		}
	}
	for _, line := range got {
		if event, ok := feedEvent(line.Text, opt.LogIgnore); ok {
			gotEvents = append(gotEvents, event)
		} else {
			gotOther[line.Text]++
		}
	}
	for i := 0; i < len(wantEvents) || i < len(gotEvents); i++ {
		switch {
		case i >= len(gotEvents):
			diff = fmt.Sprintf("feed event %d of %d is missing: want %s", i+1, len(wantEvents), compactJSON(wantEvents[i]))
		case i >= len(wantEvents):
			diff = fmt.Sprintf("unexpected feed event %d (reference logged %d): got %s", i+1, len(wantEvents), compactJSON(gotEvents[i]))
		case !reflect.DeepEqual(wantEvents[i], gotEvents[i]):
			diff = fmt.Sprintf("feed event %d: want %s, got %s", i+1, compactJSON(wantEvents[i]), compactJSON(gotEvents[i]))
		}
		if diff != "" {
			break
		}
	}
	if !reflect.DeepEqual(wantOther, gotOther) || opt.Verbose {
		info = append(info, describeLines("reference", wantOther)...)
		info = append(info, describeLines("Go", gotOther)...)
		if opt.Verbose {
			for _, event := range gotEvents {
				info = append(info, "Go feed event: "+compactJSON(event))
			}
		}
	}
	return diff, info
}

func describeLines(who string, lines map[string]int) []string {
	texts := make([]string, 0, len(lines))
	for text := range lines {
		texts = append(texts, text)
	}
	sort.Strings(texts)
	out := make([]string, 0, len(texts))
	for _, text := range texts {
		out = append(out, fmt.Sprintf("%s logged (not compared) %dx: %s", who, lines[text], clip(text, 300)))
	}
	return out
}
