package difftest

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"whereismytrain/internal/tools"
)

// TestShowStep prints one call of a script in full: its arguments, what the TypeScript server
// answered and, once newCaller is wired, what the Go server answers after the same preceding
// steps. A mismatch report gives the step number:
//
//	DIFFTEST_SHOW=main-A:1234 go test ./internal/difftest -run TestShowStep -v
func TestShowStep(t *testing.T) {
	spec := os.Getenv("DIFFTEST_SHOW")
	if spec == "" {
		t.Skip("set DIFFTEST_SHOW=<script>:<step>, e.g. DIFFTEST_SHOW=main-A:1234, and run with -v")
	}
	name, number, _ := strings.Cut(spec, ":")
	n, err := strconv.Atoi(number)
	if err != nil {
		t.Fatalf("DIFFTEST_SHOW=%q: want <script>:<step>", spec)
	}
	c := loadCase(t, name)
	if n < 0 || n >= len(c.Steps) || c.Steps[n].Op != "call" {
		t.Fatalf("%s has %d steps and step %d is not a call", name, len(c.Steps), n)
	}
	step, exp := c.Steps[n], c.Expected[n]
	t.Logf("%s step %d: %s %s (tag %q, valid for the MCP schema: %v)", name, n, step.Tool, step.Args, step.Tag, step.SchemaValid())
	if exp.Threw != nil {
		t.Logf("TypeScript: the handler threw %q", *exp.Threw)
	} else {
		t.Logf("TypeScript answered (isError=%v):\n%s", exp.IsError, pretty(*exp.Text))
	}

	// The Go answer: the script up to and including this step, nothing compared before it.
	upTo := &Case{Name: c.Name, Steps: c.Steps[:n+1], Expected: c.Expected[:n+1]}
	opt := DefaultOptions()
	opt.FromStep, opt.ToStep, opt.ExecAll, opt.MaxMismatches = n, n, true, 0
	var got tools.Result
	var gotErr error
	opt.afterCall = func(i int, res tools.Result, err error) {
		if i == n {
			got, gotErr = res, err
		}
	}
	skipped := false
	var report *Report
	synctest.Test(t, func(t *testing.T) {
		defer func() { skipped = t.Skipped() }()
		h := NewHarness(t)
		report = Run(t, library, upTo, h, func() tools.Caller { return newCaller(t, h.Env) }, opt)
	})
	if skipped {
		return
	}
	if gotErr != nil {
		t.Logf("Go: Call returned error %q", gotErr)
	} else {
		t.Logf("Go answered (isError=%v):\n%s", got.IsError, pretty(got.Text))
	}
	report.Write(t)
}

// pretty indents JSON for reading; anything else is returned as it is.
func pretty(text string) string {
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(text), "", "  "); err != nil {
		return text
	}
	return out.String()
}
