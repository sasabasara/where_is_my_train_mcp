package difftest

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"whereismytrain/internal/tools"
)

// An update replaces the answers that differ and nothing else, and doing it again changes nothing.
func TestUpdate(t *testing.T) {
	const name = "fault-startup-gtfs" // has answers, failures and requests
	c := loadCase(t, name)
	dir := t.TempDir()
	path := filepath.Join(dir, "expected", name+".jsonl.gz")
	original, err := os.ReadFile(filepath.Join(testdata, "expected", name+".jsonl.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}

	var answered, threw []int
	for i, exp := range c.Expected {
		switch {
		case exp.Text != nil && !exp.IsError:
			answered = append(answered, i)
		case exp.Threw != nil:
			threw = append(threw, i)
		}
	}
	const text = "{\"message\":\"<b> & \u2028 \\\"quoted\\\"\"}"
	want := map[int]string{ // the line of each changed step holds this
		answered[0]: `"text":"{\"message\":\"<b> & ` + "\u2028" + ` \\\"quoted\\\"\"}","isError":false`,
		answered[1]: `"isError":true`,
		answered[2]: `"threw":"now it fails"`,
		threw[0]:    `"text":"now it answers","isError":true`,
	}
	corrupt := func(step int, res tools.Result, err error) (tools.Result, error) {
		switch step {
		case answered[0]:
			res.Text = text
		case answered[1]:
			res.IsError = true
		case answered[2]:
			return tools.Result{}, errors.New("now it fails")
		case threw[0]:
			return tools.Result{Text: "now it answers", IsError: true}, nil
		case threw[1]: // another message is not another answer
			return tools.Result{}, errors.New("fails in other words")
		}
		return res, err
	}

	opt := DefaultOptions()
	opt.Update = true
	report := runReplay(t, name, opt, func(r *replayCaller) { r.corrupt = corrupt })
	if report.Failed() || len(report.Updates) != len(want) {
		report.Write(t)
		t.Fatalf("%d updates, want %d: %+v", len(report.Updates), len(want), report.Updates)
	}
	if err := WriteUpdates(dir, name, report.Updates); err != nil {
		t.Fatal(err)
	}

	lines := func(zipped []byte) [][]byte {
		t.Helper()
		raw, err := gunzip(zipped)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Split(raw, []byte{'\n'})
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before, after := lines(original), lines(updated)
	if len(before) != len(after) {
		t.Fatalf("%d lines, want %d", len(after), len(before))
	}
	fetched := func(line []byte) string {
		_, list, _ := strings.Cut(string(line), `,"fetched":`)
		return list
	}
	for i := range before {
		part, changes := want[i]
		switch {
		case !changes && !bytes.Equal(before[i], after[i]):
			t.Errorf("line %d changed: %s", i, clip(string(after[i]), 300))
		case changes && !strings.Contains(string(after[i]), part):
			t.Errorf("line %d lacks %s: %s", i, part, clip(string(after[i]), 300))
		case changes && fetched(before[i]) != fetched(after[i]):
			t.Errorf("line %d: the recorded requests changed: %s", i, fetched(after[i]))
		}
	}

	// The same answers against the updated file: nothing left to update
	again := &Case{Name: name, Steps: c.Steps}
	if again.Expected, err = ReadJSONL[Expected](path); err != nil {
		t.Fatal(err)
	}
	for _, u := range report.Updates {
		res := tools.Result{Text: u.Text, IsError: u.IsError}
		var failure error
		if u.Threw != nil {
			res, failure = tools.Result{}, errors.New(*u.Threw)
		}
		if _, changed := answerUpdate(u.Step, again.Expected[u.Step], res, failure); changed {
			t.Errorf("step %d would be updated again", u.Step)
		}
	}
}

// Requests that differ are a failure in an update too, not something to record.
func TestUpdateReportsOtherDifferences(t *testing.T) {
	opt := DefaultOptions()
	opt.Update = true
	report := runReplay(t, "drop-recover", opt, func(r *replayCaller) {
		r.corrupt = func(step int, res tools.Result, err error) (tools.Result, error) {
			if step == r.c.Calls()/2 {
				alerts, _ := r.h.Transport.Active().ByKey("alerts")
				r.get(t.Context(), alerts.URL, alerts)
			}
			return res, err
		}
	})
	if len(report.Updates) != 0 || len(report.Mismatches) != 1 || report.Mismatches[0].Kind != "fetch" {
		t.Errorf("want one fetch mismatch and no update, got %d updates and %v", len(report.Updates), report.Mismatches)
	}
}

func TestUpdateNeedsWholeScripts(t *testing.T) {
	for _, extra := range []string{"DIFFTEST_TOOL=find_station", "DIFFTEST_STEPS=3-", "DIFFTEST_SKIP_INVALID=1", "DIFFTEST_FETCHES=0"} {
		key, value, _ := strings.Cut(extra, "=")
		env := map[string]string{"DIFFTEST_UPDATE": "1", key: value}
		if _, err := optionsFrom(func(name string) string { return env[name] }); err == nil {
			t.Errorf("DIFFTEST_UPDATE=1 with %s was accepted", extra)
		}
	}
	env := map[string]string{"DIFFTEST_UPDATE": "1"}
	if opt, err := optionsFrom(func(name string) string { return env[name] }); err != nil || !opt.Update {
		t.Errorf("DIFFTEST_UPDATE=1: Update = %v, err %v", opt.Update, err)
	}
	if opt, err := optionsFrom(func(string) string { return "" }); err != nil || opt.Update {
		t.Errorf("without the variable: Update = %v, err %v", opt.Update, err)
	}
}
