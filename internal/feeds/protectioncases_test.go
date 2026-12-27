package feeds

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"whereismytrain/internal/jsx"
)

// TestProtectionCases runs the service through the random scenarios of
// testdata/gen/protection-cases.mjs, and requires the same answer to every call
// and the same log as the reference server gave (see parity_test.go).
//
// A scenario is one feed that changes at a few moments (losing trips, gaining
// cancellations, deleted entities and SKIPPED / NO_DATA stops, with
// timestamps that move forwards, stand still or go back), a request that
// sometimes fails, and calls to FetchMTAData in between, some of them forced.
// The retry timers fire on the virtual clock in both. Together the scenarios
// cover the paths of selectFeed, applyWithdrawals, retryFeed and rebuildCache
// far beyond the hand-written cases.
func TestProtectionCases(t *testing.T) {
	type step struct {
		At     int             `json:"at"`    // seconds after the start
		Feed   *string         `json:"feed"`  // the feed from now on (base64), or null: unchanged
		Force  bool            `json:"force"` // whether the call forces a refresh
		Fail   bool            `json:"fail"`  // the feed's next request is answered 503
		Same   bool            `json:"same"`  // the result equals the previous call's
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	type scenario struct {
		Seed  int      `json:"seed"`
		Steps []step   `json:"steps"`
		Info  []string `json:"info"`
		Error []string `json:"error"`
	}
	// canonical makes two JSON texts comparable whatever their key order. The
	// reference server adds the withdrawal marker to a copy of the stop, where it
	// lands after the other keys; toObject writes keys in schema order.
	canonical := func(t *testing.T, text []byte) any {
		t.Helper()
		var v any
		if err := json.Unmarshal(text, &v); err != nil {
			t.Fatalf("%v in %s", err, text)
		}
		return v
	}

	var scenarios, calls, events int
	for line := range bytes.Lines(readGzip(t, "parity", "protection-cases.jsonl.gz")) {
		var s scenario
		if err := json.Unmarshal(line, &s); err != nil {
			t.Fatal(err)
		}
		scenarios++
		calls += len(s.Steps)
		events += len(s.Info)

		synctest.Test(t, func(t *testing.T) {
			h := newHarness(t, testStart)
			failNext := false
			h.mta.answer(func(req *http.Request) (*http.Response, error) {
				if resource(req) == numbered && failNext {
					failNext = false
					return &http.Response{StatusCode: 503, Status: "503 Service Unavailable", Body: http.NoBody}, nil
				}
				return h.mta.serveFeeds(req)
			})

			at := 0
			var previous any
			for i, step := range s.Steps {
				where := fmt.Sprintf("scenario %d, call %d (at %ds, force = %v)", s.Seed, i, step.At, step.Force)
				advance(time.Duration(step.At-at) * time.Second)
				at = step.At
				if step.Feed != nil {
					feed, err := base64.StdEncoding.DecodeString(*step.Feed)
					if err != nil {
						t.Fatal(err)
					}
					h.mta.setBytes(numbered, feed)
				}
				if step.Fail {
					failNext = true
				}
				data, err := h.svc.FetchMTAData(context.Background(), step.Force)
				synctest.Wait()

				if step.Error != "" || err != nil {
					if err == nil || err.Error() != step.Error {
						t.Fatalf("%s: err = %v, the TypeScript threw %q", where, err, step.Error)
					}
					previous = nil
					continue
				}
				entities := make([]any, len(data.Entity))
				for j, e := range data.Entity {
					entities[j] = toObject(e.ProtoReflect())
				}
				got := canonical(t, jsx.MustMarshal(jsx.NewObject().Set("entity", entities).Set("feedStatus", data.FeedStatus)))
				want := previous
				if !step.Same {
					want = canonical(t, step.Result)
				}
				if !reflect.DeepEqual(got, want) {
					gotJSON, _ := json.Marshal(got)
					wantJSON, _ := json.Marshal(want)
					t.Fatalf("%s: results differ\n        Go: %s\nTypeScript: %s", where, gotJSON, wantJSON)
				}
				previous = want
			}

			if got := h.info.lines(); !slices.Equal(got, s.Info) {
				t.Errorf("scenario %d: events differ\n        Go:\n%s\nTypeScript:\n%s", s.Seed, strings.Join(got, "\n"), strings.Join(s.Info, "\n"))
			}
			if got := h.errors.lines(); !slices.Equal(got, s.Error) {
				t.Errorf("scenario %d: error lines differ\n        Go:\n%s\nTypeScript:\n%s", s.Seed, strings.Join(got, "\n"), strings.Join(s.Error, "\n"))
			}
		})
		if t.Failed() {
			return
		}
	}
	t.Logf("%d scenarios, %d calls and %d logged events identical", scenarios, calls, events)
	if scenarios != 140 {
		t.Errorf("%d scenarios, want 140", scenarios)
	}
}
