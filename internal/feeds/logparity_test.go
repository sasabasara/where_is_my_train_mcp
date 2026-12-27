package feeds

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/gtfsrt"
)

// TestProtectionLogParity replays the script of
// testdata/gen/protection-logs.mjs, which ran the TypeScript service through a
// drop, a short retry, a recovery, a failed retry, an expiry and an unprotected
// drop, and saved every line it logged. The Go service must log the same
// events with the same fields in the same order.
func TestProtectionLogParity(t *testing.T) {
	var typescript struct {
		Info  []string `json:"info"`  // console.info: the feed_* events
		Error []string `json:"error"` // console.error
	}
	saved, err := os.ReadFile(filepath.Join("testdata", "parity", "protection-logs.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(saved, &typescript); err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, time.Date(2026, time.October, 11, 18, 59, 0, 0, time.UTC))
		// snapshot is the script's snapshot(routes, withoutRoute): the usual
		// trips, plus trips that have a trip ID and no route.
		snapshot := func(withoutRoute int, routes ...lines) *gtfsrt.FeedMessage {
			feed := h.snapshot(routes...)
			for i := range withoutRoute {
				id := fmt.Sprintf("none-%d", i)
				feed.Entity = append(feed.Entity, &gtfsrt.FeedEntity{Id: proto.String(id), TripUpdate: &gtfsrt.TripUpdate{
					Trip:           &gtfsrt.TripDescriptor{TripId: proto.String(id)},
					StopTimeUpdate: h.snapshot(lines{"x", 1}).Entity[0].TripUpdate.StopTimeUpdate,
				}})
			}
			return feed
		}
		down := map[string]bool{}
		h.mta.answer(func(req *http.Request) (*http.Response, error) {
			if down[resource(req)] {
				return &http.Response{StatusCode: 503, Status: "503 Service Unavailable", Body: http.NoBody}, nil
			}
			return h.mta.serveFeeds(req)
		})

		// 0s: a first snapshot.
		h.mta.set(numbered, snapshot(1, lines{"GS", 4}, lines{"6", 30}, lines{"3", 20}, lines{"6X", 2}))
		h.fetch()
		// 30s: the 3 collapses. Detected, protected.
		advance(30 * time.Second)
		h.mta.set(numbered, snapshot(1, lines{"GS", 4}, lines{"6", 30}, lines{"3", 5}, lines{"6X", 2}))
		h.fetch()
		// 35s: the retry sees the same snapshot again: short.
		advance(5 * time.Second)
		// 40s: a forced refresh sees the trains back: recovered.
		advance(5 * time.Second)
		h.mta.set(numbered, snapshot(1, lines{"GS", 4}, lines{"6", 30}, lines{"3", 19}, lines{"6X", 2}))
		h.fetch(true)
		// 70s: another collapse, and at 75s the retry fails.
		advance(30 * time.Second)
		h.mta.set(numbered, snapshot(0, lines{"GS", 4}, lines{"6", 30}, lines{"3", 2}, lines{"6X", 2}))
		h.fetch()
		h.mta.next(func(*http.Request) (*http.Response, error) { return nil, errors.New("network down") })
		advance(5 * time.Second)
		// 100s: the deadline. The reduced snapshot is accepted.
		advance(25 * time.Second)
		h.fetch()
		// 161s: a drop when the previous data is too old to hold back: logged, not protected.
		advance(61 * time.Second)
		h.mta.set(numbered, snapshot(0, lines{"GS", 4}, lines{"6", 10}, lines{"3", 2}, lines{"6X", 2}))
		h.fetch()
		// 191s: one feed is down.
		advance(30 * time.Second)
		down["gtfs-l"] = true
		h.fetch()
		synctest.Wait()

		if got := h.info.lines(); !slices.Equal(got, typescript.Info) {
			t.Errorf("events differ\n        Go:\n%s\nTypeScript:\n%s", strings.Join(got, "\n"), strings.Join(typescript.Info, "\n"))
		}
		if got := h.errors.lines(); !slices.Equal(got, typescript.Error) {
			t.Errorf("error lines differ\n        Go:\n%s\nTypeScript:\n%s", strings.Join(got, "\n"), strings.Join(typescript.Error, "\n"))
		}
		if len(typescript.Info) != 7 || len(typescript.Error) != 1 {
			t.Errorf("the saved script has %d events and %d error lines, want 7 and 1", len(typescript.Info), len(typescript.Error))
		}
	})
}
