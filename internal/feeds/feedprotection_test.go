package feeds

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/gtfsrt"
)

// Port of src/services/feedProtection.test.ts, case for case.

// The numbered-line feed, where the captured drop happened.
const numbered = "gtfs"

func canceled() *gtfsrt.TripDescriptor_ScheduleRelationship {
	return gtfsrt.TripDescriptor_CANCELED.Enum()
}

func skipped() *gtfsrt.TripUpdate_StopTimeUpdate_ScheduleRelationship {
	return gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED.Enum()
}

func noData() *gtfsrt.TripUpdate_StopTimeUpdate_ScheduleRelationship {
	return gtfsrt.TripUpdate_StopTimeUpdate_NO_DATA.Enum()
}

// relationship describes a stop's schedule_relationship the way the
// TypeScript tests compared it: the enum name, or "undefined" when unset.
func relationship(stop *gtfsrt.TripUpdate_StopTimeUpdate) string {
	if stop.ScheduleRelationship == nil {
		return "undefined"
	}
	return stop.ScheduleRelationship.String()
}

func TestFeedProtection(t *testing.T) {
	start := time.Date(2026, time.October, 11, 18, 59, 0, 0, time.UTC)

	// run is beforeEach: a fresh service whose feeds are empty until set.
	run := func(t *testing.T, name string, test func(t *testing.T, h *harness)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				test(t, newHarness(t, start))
			})
		})
	}
	expectCount := func(t *testing.T, data *Data, line string, want int) {
		t.Helper()
		if got := count(data, line); got != want {
			t.Errorf("%d trips on the %s, want %d", got, line, want)
		}
	}
	expectRequests := func(t *testing.T, h *harness, name string, want int) {
		t.Helper()
		if got := h.mta.requestsFor(name); got != want {
			t.Errorf("%d requests for %s, want %d", got, name, want)
		}
	}

	t.Run("partial feed protection", func(t *testing.T) {
		run(t, "replays the captured 190 → 156 → 190 sequence without publishing the gap or delaying callers", func(t *testing.T, h *harness) {
			captured := func(name string) []byte { return readGzip(t, "mta-numbered-2026-10-11", name+".pb.gz") }

			h.clock.set(time.Date(2026, time.October, 11, 18, 59, 3, 619e6, time.UTC))
			h.mta.setBytes(numbered, captured("before"))
			expectCount(t, h.fetch(), "3", 19)
			h.clock.set(time.Date(2026, time.October, 11, 18, 59, 8, 757e6, time.UTC))
			h.mta.setBytes(numbered, captured("partial"))
			held := h.fetch(true)
			expectCount(t, held, "3", 19)
			expectCount(t, held, "5", 10)
			if len(held.FeedStatus.StaleFeeds) != 0 {
				t.Errorf("staleFeeds = %v, want none", held.FeedStatus.StaleFeeds)
			}
			expectRequests(t, h, numbered, 2)
			// The actual recovered source timestamp is newer than the partial source.
			h.mta.setBytes(numbered, captured("recovered"))
			advance(5000 * time.Millisecond)
			recovered := h.fetch()
			expectCount(t, recovered, "3", 19)
			want := decodeFeed(t, captured("recovered")).Entity
			if len(recovered.Entity) != len(want) {
				t.Fatalf("%d entities, want the %d of the recovered snapshot", len(recovered.Entity), len(want))
			}
			for i := range want {
				if !proto.Equal(recovered.Entity[i], want[i]) {
					t.Fatalf("entity %d differs from the recovered snapshot:\n got %v\nwant %v", i, recovered.Entity[i], want[i])
				}
			}
			expectRequests(t, h, numbered, 3)
			if got := h.mta.requests(); got != 17 { // 8 + 8 + only the affected feed
				t.Errorf("%d requests in all, want 17", got)
			}
			if !h.logged("feed_recovered") {
				t.Errorf("no feed_recovered event:\n%s", h.info.String())
			}
		})

		for _, name := range []string{"gtfs", "gtfs-nqrw", "gtfs-g", "gtfs-ace", "gtfs-bdfm", "gtfs-jz", "gtfs-l", "gtfs-si"} {
			run(t, fmt.Sprintf("protects %s and shares one retry among concurrent callers", name), func(t *testing.T, h *harness) {
				h.seed(name, lines{"X", 20})
				h.mta.set(name, h.snapshot(lines{"X", 5}))
				// The requests take a while, so the three callers share one refresh.
				h.mta.delay(100 * time.Millisecond)
				for _, result := range h.fetchAll(3) {
					expectCount(t, result, "X", 20)
				}
				expectRequests(t, h, name, 2)
				advance(5000 * time.Millisecond)
				expectRequests(t, h, name, 3)
				advance(10000 * time.Millisecond)
				expectRequests(t, h, name, 3)
			})
		}

		run(t, "detects a per-line collapse even when other lines keep the total unchanged", func(t *testing.T, h *harness) {
			h.seed(numbered, lines{"3", 20}, lines{"6", 80})
			h.mta.set(numbered, h.snapshot(lines{"3", 5}, lines{"6", 95}))
			expectCount(t, h.fetch(), "3", 20)
		})

		run(t, "accepts ordinary decreases without retrying", func(t *testing.T, h *harness) {
			h.seed(numbered, lines{"3", 20})
			h.mta.set(numbered, h.snapshot(lines{"3", 18}))
			expectCount(t, h.fetch(), "3", 18)
			advance(5000 * time.Millisecond)
			expectRequests(t, h, numbered, 2)
		})

		run(t, "accepts a valid empty feed at startup", func(t *testing.T, h *harness) {
			if data := h.fetch(); data.Entity == nil || len(data.Entity) != 0 {
				t.Errorf("entity = %v, want an empty list", data.Entity)
			}
			advance(5000 * time.Millisecond)
			expectRequests(t, h, numbered, 1)
		})

		run(t, "does not silently hold data over 60 seconds old, or compare baselines over two minutes old", func(t *testing.T, h *harness) {
			h.seed(numbered, lines{"3", 20})
			h.clock.jump(31000 * time.Millisecond)
			h.mta.set(numbered, h.snapshot(lines{"3", 5}))
			expectCount(t, h.fetch(), "3", 5)
			advance(5000 * time.Millisecond)
			expectRequests(t, h, numbered, 2)
			h.info.clear()
			h.clock.jump(121000 * time.Millisecond)
			h.mta.set(numbered, h.snapshot())
			expectCount(t, h.fetch(), "3", 0)
			synctest.Wait()
			if logged := h.info.String(); logged != "" {
				t.Errorf("events were logged, want none:\n%s", logged)
			}
		})

		run(t, "uses source age rather than fetch age to cap silent fallback at 60 seconds", func(t *testing.T, h *harness) {
			h.mta.set(numbered, snapshotAt(h.clock.seconds()-50, lines{"3", 20}))
			h.fetch()
			h.mta.set(numbered, h.snapshot(lines{"3", 5}))
			expectCount(t, h.fetch(true), "3", 20)
			advance(10000 * time.Millisecond)
			expectCount(t, h.fetch(), "3", 5)
		})

		run(t, "accepts a persistent reduction at the fixed deadline, without extending it on repeated detections", func(t *testing.T, h *harness) {
			h.seed(numbered, lines{"3", 20})
			h.mta.set(numbered, h.snapshot(lines{"3", 5}))
			h.fetch()
			advance(10000 * time.Millisecond)
			h.mta.set(numbered, h.snapshot(lines{"3", 4}))
			expectCount(t, h.fetch(true), "3", 20)
			advance(10000 * time.Millisecond)
			h.mta.set(numbered, h.snapshot())
			expectCount(t, h.fetch(true), "3", 20)
			advance(10000 * time.Millisecond)
			expectCount(t, h.fetch(), "3", 0)
		})

		run(t, "does not treat a repeat of the partial source version as recovery", func(t *testing.T, h *harness) {
			h.seed(numbered, lines{"3", 20})
			partial := h.snapshot(lines{"3", 5})
			h.mta.set(numbered, partial)
			h.fetch()
			// Even an apparent count recovery needs a newer source revision.
			h.mta.set(numbered, snapshotAt(int64(partial.Header.GetTimestamp()), lines{"3", 19}))
			advance(5000 * time.Millisecond)
			expectCount(t, h.fetch(), "3", 20)
			if h.logged("feed_recovered") {
				t.Errorf("a feed_recovered event was logged:\n%s", h.info.String())
			}
		})

		run(t, "carries cancellations, deleted entities, skipped stops and NO_DATA into fallback predictions", func(t *testing.T, h *harness) {
			// seed(), keeping what callers were given before the drop.
			h.mta.set(numbered, h.snapshot(lines{"3", 20}))
			seeded := h.fetch()
			h.clock.jump(30000 * time.Millisecond)
			partial := h.snapshot(lines{"3", 5})
			partial.Entity[0].TripUpdate.Trip.ScheduleRelationship = canceled()
			partial.Entity[1].TripUpdate.StopTimeUpdate[0].ScheduleRelationship = skipped()
			partial.Entity[2].TripUpdate.StopTimeUpdate[0].ScheduleRelationship = noData()
			partial.Entity[3].TripUpdate.Trip.ScheduleRelationship = gtfsrt.TripDescriptor_DELETED.Enum()
			partial.Entity[4] = &gtfsrt.FeedEntity{Id: proto.String("3-4"), IsDeleted: proto.Bool(true)}
			h.mta.set(numbered, partial)
			held := h.fetch()
			expectCount(t, held, "3", 17)
			if find(held, "3-0") != nil {
				t.Error("the canceled trip 3-0 is still listed")
			}
			if got := relationship(find(held, "3-1").TripUpdate.StopTimeUpdate[0]); got != "SKIPPED" {
				t.Errorf("3-1 first stop is %s, want SKIPPED", got)
			}
			if got := relationship(find(held, "3-2").TripUpdate.StopTimeUpdate[0]); got != "NO_DATA" {
				t.Errorf("3-2 first stop is %s, want NO_DATA", got)
			}
			// Go only: the markers went onto copies. Data that callers already
			// hold is never modified.
			expectCount(t, seeded, "3", 20)
			for _, id := range []string{"3-1", "3-2"} {
				if got := relationship(find(seeded, id).TripUpdate.StopTimeUpdate[0]); got != "undefined" {
					t.Errorf("published data was modified: %s first stop is now %s", id, got)
				}
			}
		})

		run(t, "does not mistake finished trips for an incomplete feed", func(t *testing.T, h *harness) {
			initial := h.snapshot(lines{"3", 20})
			for _, e := range initial.Entity[5:] {
				e.TripUpdate.StopTimeUpdate = []*gtfsrt.TripUpdate_StopTimeUpdate{
					{Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Time: proto.Int64(h.clock.seconds() + 10)}},
				}
			}
			h.mta.set(numbered, initial)
			h.fetch()
			h.clock.jump(30000 * time.Millisecond)
			h.mta.set(numbered, h.snapshot(lines{"3", 5}))
			expectCount(t, h.fetch(), "3", 5)
			advance(5000 * time.Millisecond)
			expectRequests(t, h, numbered, 2)
		})

		run(t, "bounds protection even when the background retry fails", func(t *testing.T, h *harness) {
			h.seed(numbered, lines{"3", 20})
			h.mta.set(numbered, h.snapshot(lines{"3", 5}))
			h.fetch()
			h.mta.next(func(*http.Request) (*http.Response, error) { return nil, errors.New("network down") })
			advance(5000 * time.Millisecond)
			expectCount(t, h.fetch(), "3", 20)
			advance(25000 * time.Millisecond)
			expectCount(t, h.fetch(), "3", 5)
			if !h.logged("feed_retry_failed") {
				t.Errorf("no feed_retry_failed event:\n%s", h.info.String())
			}
		})

		run(t, "prevents a delayed retry from overwriting a newer regular refresh", func(t *testing.T, h *harness) {
			h.seed(numbered, lines{"3", 20})
			h.mta.set(numbered, h.snapshot(lines{"3", 5}))
			h.fetch()
			retry := h.mta.holdNext()
			advance(5000 * time.Millisecond)
			expectRequests(t, h, numbered, 3) // the retry is out, unanswered
			h.mta.set(numbered, h.snapshot(lines{"3", 22}))
			expectCount(t, h.fetch(true), "3", 22)
			retry.finish(respondFeed(snapshotAt(h.clock.seconds()-1, lines{"3", 19})))
			advance(0)
			expectCount(t, h.fetch(), "3", 22)
		})

		run(t, "rejects an older source version even if its request completed later", func(t *testing.T, h *harness) {
			h.seed(numbered, lines{"3", 20})
			h.mta.set(numbered, snapshotAt(h.clock.seconds()-60, lines{"3", 25}))
			expectCount(t, h.fetch(), "3", 20)
		})

		run(t, "does not extend unrelated feed cache lifetimes when the retry publishes recovery", func(t *testing.T, h *harness) {
			h.seed(numbered, lines{"3", 20})
			h.mta.set(numbered, h.snapshot(lines{"3", 5}))
			h.fetch()
			h.clock.jump(1000 * time.Millisecond)
			h.mta.set(numbered, h.snapshot(lines{"3", 20}))
			advance(5000 * time.Millisecond)
			expectRequests(t, h, "gtfs-l", 2)
			advance(25000 * time.Millisecond)
			h.fetch()
			expectRequests(t, h, "gtfs-l", 3)
		})
	})

	t.Run("feed protection audit regressions", func(t *testing.T) {
		run(t, "applies cancellations and skipped stops when optional route/date fields are omitted", func(t *testing.T, h *harness) {
			h.seed(numbered, lines{"3", 20})
			partial := h.snapshot(lines{"3", 5})
			partial.Entity[0].TripUpdate.Trip = &gtfsrt.TripDescriptor{TripId: proto.String("3-0"), ScheduleRelationship: canceled()}
			partial.Entity[1].TripUpdate.Trip = &gtfsrt.TripDescriptor{TripId: proto.String("3-1")}
			partial.Entity[1].TripUpdate.StopTimeUpdate[0].ScheduleRelationship = skipped()
			h.mta.set(numbered, partial)
			held := h.fetch()
			if find(held, "3-0") != nil {
				t.Error("the canceled trip 3-0 is still listed")
			}
			if got := relationship(find(held, "3-1").TripUpdate.StopTimeUpdate[0]); got != "SKIPPED" {
				t.Errorf("3-1 first stop is %s, want SKIPPED", got)
			}
		})

		run(t, "propagates NO_DATA through cached downstream stops until new timing information resumes", func(t *testing.T, h *harness) {
			baseline := h.snapshot(lines{"3", 20})
			baseline.Entity[0].TripUpdate.StopTimeUpdate = nil
			for sequence := uint32(1); sequence <= 5; sequence++ {
				baseline.Entity[0].TripUpdate.StopTimeUpdate = append(baseline.Entity[0].TripUpdate.StopTimeUpdate, &gtfsrt.TripUpdate_StopTimeUpdate{
					StopSequence: proto.Uint32(sequence), StopId: proto.String(fmt.Sprintf("stop-%d", sequence)),
					Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Time: proto.Int64(h.clock.seconds() + 600)},
				})
			}
			h.mta.set(numbered, baseline)
			h.fetch()
			h.clock.jump(30000 * time.Millisecond)
			partial := h.snapshot(lines{"3", 5})
			partial.Entity[0].TripUpdate.StopTimeUpdate = []*gtfsrt.TripUpdate_StopTimeUpdate{
				{StopSequence: proto.Uint32(1), StopId: proto.String("stop-1"), ScheduleRelationship: noData()},
				{StopSequence: proto.Uint32(3), StopId: proto.String("stop-3"), ScheduleRelationship: skipped()},
				{StopSequence: proto.Uint32(4), StopId: proto.String("stop-4"), Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Time: proto.Int64(h.clock.seconds() + 600)}},
			}
			h.mta.set(numbered, partial)
			held := h.fetch()
			var got []string
			for _, stop := range find(held, "3-0").TripUpdate.StopTimeUpdate {
				got = append(got, relationship(stop))
			}
			if want := []string{"NO_DATA", "NO_DATA", "SKIPPED", "undefined", "undefined"}; !slices.Equal(got, want) {
				t.Errorf("stops are %v, want %v", got, want)
			}
		})

		run(t, "refreshes after an idle interval even if an old protection and every cached feed have expired", func(t *testing.T, h *harness) {
			h.seed(numbered, lines{"3", 20})
			h.mta.set(numbered, h.snapshot(lines{"3", 5}))
			h.fetch()
			advance(5000 * time.Millisecond)        // short retry leaves protection in place
			h.clock.jump(360000 * time.Millisecond) // idle/frozen process, no background polling
			h.mta.set(numbered, h.snapshot(lines{"3", 22}))
			refreshed := h.fetch()
			expectCount(t, refreshed, "3", 22)
			if len(refreshed.FeedStatus.FailedFeeds) != 0 {
				t.Errorf("failedFeeds = %v, want none", refreshed.FeedStatus.FailedFeeds)
			}
		})

		run(t, "does not let a far-future timestamp block subsequent valid feed revisions", func(t *testing.T, h *harness) {
			h.mta.set(numbered, snapshotAt(h.clock.seconds()+3600, lines{"3", 20}))
			first := h.fetch()
			if !slices.Contains(first.FeedStatus.FailedFeeds, "1234567s") {
				t.Errorf("failedFeeds = %v, want 1234567s among them", first.FeedStatus.FailedFeeds)
			}
			h.clock.jump(30000 * time.Millisecond)
			h.mta.set(numbered, h.snapshot(lines{"3", 22}))
			expectCount(t, h.fetch(), "3", 22)
		})
	})
}
