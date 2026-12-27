package difftest

import (
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"

	"whereismytrain/internal/tools"
)

const testdata = "testdata"

var library = NewLibrary(filepath.Join(testdata, "corpus"))

// Scripts are read once per test binary: the two generated ones are 27 MB of JSON each.
var cases sync.Map // name -> func() (*Case, error)

func loadCase(t testing.TB, name string) *Case {
	t.Helper()
	load, _ := cases.LoadOrStore(name, sync.OnceValues(func() (*Case, error) { return LoadCase(testdata, name) }))
	c, err := load.(func() (*Case, error))()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func caseNames(t testing.TB) []string {
	t.Helper()
	names, err := CaseNames(testdata)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatal("no scripts under testdata/scripts")
	}
	return names
}

// TestCorpus is the acceptance test of the tool handlers: every script under testdata/scripts is
// run against them (newCaller in wire_test.go) on recorded MTA data with a fake clock, and each
// answer must be byte-identical to the reference server's (testdata/expected).
//
//	go test ./internal/difftest -run 'TestCorpus/main-A'
//	DIFFTEST_TOOL=find_station DIFFTEST_MAX=5 go test ./internal/difftest -run TestCorpus/main-A
//
// See OptionsFromEnv for the DIFFTEST_* variables. With DIFFTEST_UPDATE=1 the expected answers that
// differ are replaced; a script with any other mismatch fails and its file stays as it is.
func TestCorpus(t *testing.T) {
	opt, err := OptionsFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range caseNames(t) {
		t.Run(name, func(t *testing.T) {
			c := loadCase(t, name)
			// One bubble per script: a fresh server with its own fake clock.
			skipped := false
			var report *Report
			synctest.Test(t, func(t *testing.T) {
				defer func() { skipped = t.Skipped() }()
				h := NewHarness(t)
				report = Run(t, library, c, h, func() tools.Caller { return newCaller(t, h.Env) }, opt)
				report.Write(t)
			})
			// A skip inside the bubble does not mark the subtest itself as skipped; without this an
			// unwired newCaller would read as PASS.
			if skipped {
				t.SkipNow()
			}
			if opt.Update && report != nil && !report.Failed() {
				if err := WriteUpdates(testdata, name, report.Updates); err != nil {
					t.Fatal(err)
				}
				t.Log(updateSummary(name, report.Updates))
			}
		})
	}
}
