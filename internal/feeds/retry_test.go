package feeds

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Who owns a protected feed while a retry and a regular refresh are both in
// flight. In the TypeScript every request for a feed takes the next revision
// number; an answer is only used if no later request for that feed has
// started, and a retry's answer only if its protection is still the one in
// force. Each case here pins one half of that rule on its own. (The
// TypeScript suite has a single case for it, in which the source timestamp
// alone would have decided the same way.)
//
// The expected outcomes are not hand-written: testdata/gen/retry-ownership.mjs
// ran the same sequences against mtaService.ts and saved what each call
// returned and what was logged.
func TestRetryOwnership(t *testing.T) {
	var typescript map[string]struct {
		Seen   []string `json:"seen"`   // what the calls returned, in order
		Events []string `json:"events"` // the feed_* events logged
		Errors []string `json:"errors"` // console.error lines
	}
	saved, err := os.ReadFile(filepath.Join("testdata", "parity", "retry-ownership.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(saved, &typescript); err != nil {
		t.Fatal(err)
	}

	trains := func(data *Data) string { return fmt.Sprint(count(data, "3")) }

	cases := 0
	run := func(name string, sequence func(h *harness) (seen []string)) {
		cases++
		inBubble(t, name, func(t *testing.T, h *harness) {
			want, ok := typescript[name]
			if !ok {
				t.Fatal("not in retry-ownership.json")
			}
			seen := sequence(h)
			synctest.Wait()
			if !slices.Equal(seen, want.Seen) {
				t.Errorf("the calls returned %v, the TypeScript returned %v", seen, want.Seen)
			}
			events := []string{}
			for _, line := range h.info.lines() {
				name, _ := strings.CutPrefix(line, `{"event":"`)
				events = append(events, name[:strings.Index(name, `"`)])
			}
			if !slices.Equal(events, want.Events) {
				t.Errorf("events %v, the TypeScript logged %v", events, want.Events)
			}
			if errors := h.errors.lines(); !slices.Equal(errors, want.Errors) {
				t.Errorf("error lines %q, the TypeScript logged %q", errors, want.Errors)
			}
		})
	}

	// The forced refresh at 5s brings the trains back and ends the protection.
	// The retry's answer arrives afterwards, stamped later still: not used.
	run("a retry answered after a regular refresh is dropped, even with a newer snapshot", func(h *harness) (seen []string) {
		h.seed(numbered, lines{"3", 20})
		h.mta.set(numbered, h.snapshot(lines{"3", 5}))
		h.fetch()
		retry := h.mta.holdNextFor(numbered)
		advance(5 * time.Second)
		h.mta.set(numbered, h.snapshot(lines{"3", 22}))
		seen = append(seen, trains(h.fetch(true)))
		retry.finish(respondFeed(snapshotAt(h.clock.seconds()+1, lines{"3", 19})))
		advance(0)
		return append(seen, trains(h.fetch()))
	})

	// The forced refresh at 5s fails for this feed. It still was the later
	// request, so the retry's answer (the trains are back) is not used.
	run("a retry answered after a regular refresh is dropped, even if that refresh failed", func(h *harness) (seen []string) {
		h.seed(numbered, lines{"3", 20})
		h.mta.set(numbered, h.snapshot(lines{"3", 5}))
		h.fetch()
		retry := h.mta.holdNextFor(numbered)
		advance(5 * time.Second)
		h.mta.nextFor(numbered, func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 503, Status: "503 Service Unavailable", Body: http.NoBody}, nil
		})
		held := h.fetch(true)
		stale, _ := json.Marshal(held.FeedStatus.StaleFeeds)
		seen = append(seen, trains(held), string(stale))
		retry.finish(respondFeed(h.snapshot(lines{"3", 21})))
		advance(0)
		return append(seen, trains(h.fetch()))
	})

	// The previous snapshot is 50 seconds old at the source, so the protection
	// lasts 10 seconds and ends while the retry is still out.
	run("a retry answered after its protection ended is dropped", func(h *harness) (seen []string) {
		h.mta.set(numbered, snapshotAt(h.clock.seconds()-50, lines{"3", 20}))
		h.fetch()
		h.mta.set(numbered, h.snapshot(lines{"3", 5}))
		seen = append(seen, trains(h.fetch(true)))
		retry := h.mta.holdNextFor(numbered)
		advance(5 * time.Second) // the retry is out
		advance(5 * time.Second) // the deadline
		seen = append(seen, trains(h.fetch()))
		retry.finish(respondFeed(h.snapshot(lines{"3", 20})))
		advance(0)
		return append(seen, trains(h.fetch()))
	})

	// A forced refresh starts just before the retry and its request for this
	// feed is slow. The retry starts meanwhile, is answered at once and comes
	// up short. The slow answer then has the trains back; it is not used,
	// because the retry was the later request, and the protection runs its course.
	run("a regular refresh answered after a retry started is dropped", func(h *harness) (seen []string) {
		h.seed(numbered, lines{"3", 20})
		h.mta.set(numbered, h.snapshot(lines{"3", 5}))
		h.fetch()
		advance(4900 * time.Millisecond)
		regular := h.mta.holdNextFor(numbered)
		result := make(chan *Data, 1)
		go func() { result <- h.fetch(true) }()
		synctest.Wait()
		advance(100 * time.Millisecond)
		seen = append(seen, fmt.Sprintf("requests=%d", h.mta.requestsFor(numbered)))
		regular.finish(respondFeed(h.snapshot(lines{"3", 22})))
		seen = append(seen, trains(<-result))
		advance(25 * time.Second)
		return append(seen, trains(h.fetch()))
	})

	// The same, but the slow answer is a failure. It is not this feed's
	// failure to report any more: no error line, and the feed is not stale.
	run("a regular refresh that fails after a retry started is not counted as a failure", func(h *harness) (seen []string) {
		h.seed(numbered, lines{"3", 20})
		h.mta.set(numbered, h.snapshot(lines{"3", 5}))
		h.fetch()
		advance(4900 * time.Millisecond)
		regular := h.mta.holdNextFor(numbered)
		result := make(chan *Data, 1)
		go func() { result <- h.fetch(true) }()
		synctest.Wait()
		advance(100 * time.Millisecond)
		seen = append(seen, fmt.Sprintf("requests=%d", h.mta.requestsFor(numbered)))
		regular.finish(&http.Response{StatusCode: 503, Status: "503 Service Unavailable", Body: http.NoBody})
		held := <-result
		stale, _ := json.Marshal(held.FeedStatus.StaleFeeds)
		return append(seen, trains(held), string(stale))
	})

	if cases != len(typescript) {
		t.Errorf("%d cases here, %d in retry-ownership.json", cases, len(typescript))
	}
}
