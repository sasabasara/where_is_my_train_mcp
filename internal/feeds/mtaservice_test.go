package feeds

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/gtfsrt"
)

// Port of src/services/mtaService.test.ts, case for case.

// plainMTA is that file's fetch mock. By default every feed has one trip whose
// route is the resource name ("gtfs-l") and a header without a timestamp.
type plainMTA struct {
	clock *testClock
	// failing are the feeds that answer 503 ("*" for all of them).
	failing        map[string]bool
	emptyFeeds     bool
	oldFeeds       bool
	feedAgeSeconds int64
}

func (p *plainMTA) respond(req *http.Request) (*http.Response, error) {
	key := resource(req) // e.g. "gtfs-l", "gtfs"
	if p.failing[key] || p.failing["*"] {
		return respondStatus(503, "down"), nil
	}
	feed := &gtfsrt.FeedMessage{Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")}}
	if p.emptyFeeds || p.oldFeeds || p.feedAgeSeconds != 0 {
		age := p.feedAgeSeconds
		if p.oldFeeds {
			age = 600
		}
		feed.Header.Timestamp = proto.Uint64(uint64(p.clock.seconds() - age))
	}
	if !p.emptyFeeds {
		feed.Entity = []*gtfsrt.FeedEntity{{Id: proto.String(key), TripUpdate: &gtfsrt.TripUpdate{
			Trip: &gtfsrt.TripDescriptor{RouteId: proto.String(key)},
		}}}
	}
	return respondFeed(feed), nil
}

// routes is the sorted route IDs of the trips in data.
func routes(data *Data) []string {
	var ids []string
	for _, e := range data.Entity {
		ids = append(ids, e.GetTripUpdate().GetTrip().GetRouteId())
	}
	slices.Sort(ids)
	return ids
}

func TestMTAService(t *testing.T) {
	start := time.Date(2026, time.September, 24, 1, 0, 0, 0, time.UTC)
	const allUnavailable = "All MTA real-time feeds unavailable"

	// run is beforeEach: a fresh service whose feeds come from a plainMTA.
	run := func(t *testing.T, name string, test func(t *testing.T, h *harness, mta *plainMTA)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, start)
				mta := &plainMTA{clock: h.clock, failing: map[string]bool{}}
				h.mta.answer(mta.respond)
				test(t, h, mta)
			})
		})
	}

	t.Run("fetchMTAData", func(t *testing.T) {
		run(t, "expires the combined cache when a source reaches the five-minute age limit", func(t *testing.T, h *harness, mta *plainMTA) {
			mta.feedAgeSeconds = 290
			h.fetch()
			h.clock.jump(15 * time.Second)
			h.fetch()
			if got := h.mta.requests(); got != 16 {
				t.Errorf("requests = %d, want 16", got)
			}
		})

		run(t, "accepts a valid empty feed instead of treating no service as a failed feed", func(t *testing.T, h *harness, mta *plainMTA) {
			mta.emptyFeeds = true
			data := h.fetch()
			if data.Entity == nil || len(data.Entity) != 0 {
				t.Errorf("entity = %v, want an empty list", data.Entity)
			}
			if data.FeedStatus.Successful != 8 {
				t.Errorf("successful = %d, want 8", data.FeedStatus.Successful)
			}
		})

		run(t, "rejects feeds whose own timestamp is over five minutes old even when HTTP succeeds", func(t *testing.T, h *harness, mta *plainMTA) {
			mta.oldFeeds = true
			_, err := h.svc.FetchMTAData(context.Background(), false)
			if err == nil || !strings.Contains(err.Error(), allUnavailable) {
				t.Errorf("err = %v, want %q", err, allUnavailable)
			}
			if got := strings.Count(h.errors.String(), "Feed timestamp is more than five minutes old"); got != 8 {
				t.Errorf("%d feeds were rejected as old, want 8:\n%s", got, h.errors.String())
			}
		})

		run(t, "times out a body that stalls after successful HTTP headers", func(t *testing.T, h *harness, mta *plainMTA) {
			h.mta.answer(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: stalledBody{req.Context()}}, nil
			})
			result := make(chan error, 1)
			go func() {
				_, err := h.svc.FetchMTAData(context.Background(), false)
				result <- err
			}()
			synctest.Wait()
			if got := h.mta.requests(); got != 8 {
				t.Fatalf("requests = %d, want 8", got)
			}
			select {
			case err := <-result:
				t.Fatalf("returned before the deadline: %v", err)
			default:
			}
			started := time.Now()
			err := <-result
			if err == nil || !strings.Contains(err.Error(), allUnavailable) {
				t.Errorf("err = %v, want %q", err, allUnavailable)
			}
			if waited := time.Since(started); waited != 10*time.Second {
				t.Errorf("gave up after %v, want 10s", waited)
			}
			if got := strings.Count(h.errors.String(), "Feed request timed out after 10 seconds"); got != 8 {
				t.Errorf("%d feeds timed out, want 8:\n%s", got, h.errors.String())
			}
		})

		run(t, "combines all 8 feeds", func(t *testing.T, h *harness, mta *plainMTA) {
			data := h.fetch()
			if len(data.Entity) != 8 {
				t.Errorf("%d entities, want 8", len(data.Entity))
			}
			status := data.FeedStatus
			if status.Successful != 8 || status.Failed != 0 ||
				status.FailedFeeds == nil || len(status.FailedFeeds) != 0 ||
				status.StaleFeeds == nil || len(status.StaleFeeds) != 0 {
				t.Errorf("feedStatus = %+v, want 8 successful and empty lists", status)
			}
		})

		run(t, "shares one fetch between concurrent callers", func(t *testing.T, h *harness, mta *plainMTA) {
			// The requests take a while, so all three callers are waiting on
			// the same refresh rather than finding the cache filled.
			h.mta.delay(100 * time.Millisecond)
			results := h.fetchAll(3)
			if got := h.mta.requests(); got != 8 {
				t.Errorf("requests = %d, want 8", got)
			}
			if results[0] != results[1] || results[1] != results[2] {
				t.Error("callers got different results from the shared refresh")
			}
		})

		run(t, "reports a failed feed with no previous data", func(t *testing.T, h *harness, mta *plainMTA) {
			mta.failing["gtfs-l"] = true
			data := h.fetch()
			if slices.Contains(routes(data), "gtfs-l") {
				t.Errorf("routes = %v, should not contain gtfs-l", routes(data))
			}
			if !equalStrings(data.FeedStatus.FailedFeeds, []string{"l"}) {
				t.Errorf("failedFeeds = %v, want [l]", data.FeedStatus.FailedFeeds)
			}
		})

		run(t, "keeps serving a failed feed from its last good fetch for up to 5 minutes", func(t *testing.T, h *harness, mta *plainMTA) {
			h.fetch()
			mta.failing["gtfs-l"] = true

			h.clock.jump(60 * time.Second)
			recent := h.fetch()
			if !slices.Contains(routes(recent), "gtfs-l") {
				t.Errorf("routes = %v, should contain gtfs-l", routes(recent))
			}
			if !equalStrings(recent.FeedStatus.StaleFeeds, []string{"l"}) || len(recent.FeedStatus.FailedFeeds) != 0 {
				t.Errorf("feedStatus = %+v, want staleFeeds [l] and no failedFeeds", recent.FeedStatus)
			}

			h.clock.jump(5 * 60 * time.Second)
			old := h.fetch()
			if slices.Contains(routes(old), "gtfs-l") {
				t.Errorf("routes = %v, should not contain gtfs-l", routes(old))
			}
			if !equalStrings(old.FeedStatus.FailedFeeds, []string{"l"}) {
				t.Errorf("failedFeeds = %v, want [l]", old.FeedStatus.FailedFeeds)
			}
		})

		run(t, "throws instead of reporting zero trains when every feed is down", func(t *testing.T, h *harness, mta *plainMTA) {
			mta.failing["*"] = true
			_, err := h.svc.FetchMTAData(context.Background(), false)
			if err == nil || !strings.Contains(err.Error(), allUnavailable) {
				t.Errorf("err = %v, want %q", err, allUnavailable)
			}
		})
	})
}
