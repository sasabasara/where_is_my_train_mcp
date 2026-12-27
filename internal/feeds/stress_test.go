package feeds

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/gtfsrt"
)

// TestStress runs the service the way the Go server will: many goroutines
// calling it at once (some forcing a refresh, some giving up early), the
// poller, the retry timers, and upstream feeds that keep changing under them.
// Run it with -race.
//
// Every 75 seconds the numbered-line feed replays the captured incident
// (before -> partial -> recovered, re-stamped to the current time), and the
// A/C/E feed loses most of a line while it also cancels a trip and marks stops
// as skipped. A gap lasts 1 to 4 seconds on the numbered lines and 6 to 9 on
// the A/C/E, and is timed to be open when the poller refreshes, so it is
// always seen; what ends the protection (the retry, the next poll, or a
// caller forcing a refresh) varies. Requests take up to 300 ms and a few fail.
// Time is the bubble's virtual clock, so minutes of this run in seconds.
//
// What must hold for every result any caller ever gets:
//   - the gap is never published: the 3 and 5 trains of the capture and the A
//     trains are all there;
//   - a result does not change after it is returned (the protection adds its
//     markers to copies);
//   - refreshes never overlap, and nothing leaks when the service stops.
func TestStress(t *testing.T) {
	const (
		cycle   = 75 * time.Second
		callers = 12
	)
	// Four cycles (eight gaps) by default; FEEDS_STRESS=30m soaks for longer,
	// and FEEDS_STRESS_SEED varies the callers' timing.
	duration, seed := 4*cycle, uint64(1)
	if v := os.Getenv("FEEDS_STRESS"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatalf("FEEDS_STRESS: %v", err)
		}
		duration = d
	}
	if v := os.Getenv("FEEDS_STRESS_SEED"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatalf("FEEDS_STRESS_SEED: %v", err)
		}
		seed = n
	}
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, testStart)
		began := time.Now()

		// The captured incident, decoded once and re-stamped per request.
		capturedAt := map[string]int64{}
		captured := map[string]*gtfsrt.FeedMessage{}
		for _, name := range []string{"before", "partial", "recovered"} {
			feed := decodeFeed(t, readGzip(t, "mta-numbered-2026-10-11", name+".pb.gz"))
			captured[name], capturedAt[name] = feed, int64(feed.Header.GetTimestamp())
		}
		restamp := func(name string, now int64) []byte {
			feed := proto.Clone(captured[name]).(*gtfsrt.FeedMessage)
			shift := now - capturedAt[name]
			feed.Header.Timestamp = proto.Uint64(uint64(now))
			for _, e := range feed.Entity {
				for _, stop := range e.GetTripUpdate().GetStopTimeUpdate() {
					for _, event := range []*gtfsrt.TripUpdate_StopTimeEvent{stop.Arrival, stop.Departure} {
						if event != nil && event.Time != nil {
							event.Time = proto.Int64(*event.Time + shift)
						}
					}
				}
				if v := e.GetVehicle(); v != nil && v.Timestamp != nil {
					v.Timestamp = proto.Uint64(uint64(int64(*v.Timestamp) + shift))
				}
			}
			return encode(feed)
		}
		// The A/C/E feed: 30 A trains and 40 C trains, or 3 A trains during a
		// gap, when the feed also withdraws things explicitly.
		lettered := func(gap bool, now int64) []byte {
			if !gap {
				return encode(snapshotAt(now, lines{"A", 30}, lines{"C", 40}))
			}
			feed := snapshotAt(now, lines{"A", 3}, lines{"C", 40})
			feed.Entity[0].TripUpdate.StopTimeUpdate[0].ScheduleRelationship = skipped()
			feed.Entity[1].TripUpdate.StopTimeUpdate[0].ScheduleRelationship = noData()
			feed.Entity[3].TripUpdate.Trip.ScheduleRelationship = canceled() // C-0
			return encode(feed)
		}

		// phase says what a feed serves at a moment: each cycle has one gap,
		// starting at `offset` into the cycle and lasting shortest seconds or
		// up to three seconds more.
		phase := func(offset time.Duration, shortest int) string {
			elapsed := time.Since(began)
			into := elapsed % cycle
			gap := time.Duration(shortest+int(elapsed/cycle)%4) * time.Second
			switch {
			case into < offset:
				return "before"
			case into < offset+gap:
				return "partial"
			}
			return "recovered"
		}

		// The fake MTA. Bodies are cached per second: several requests in the
		// same second get the same snapshot, as from the real feed.
		var (
			mu       sync.Mutex
			bodies   = map[string][]byte{}
			inFlight = map[string]int{}
			most     = map[string]int{}
			failed   atomic.Int64
		)
		body := func(key string, make func() []byte) []byte {
			mu.Lock()
			defer mu.Unlock()
			b, ok := bodies[key]
			if !ok {
				if len(bodies) > 64 {
					clear(bodies)
				}
				b = make()
				bodies[key] = b
			}
			return b
		}
		var requests atomic.Uint64
		h.mta.answer(func(req *http.Request) (*http.Response, error) {
			name := resource(req)
			mu.Lock()
			inFlight[name]++
			most[name] = max(most[name], inFlight[name])
			mu.Unlock()
			defer func() {
				mu.Lock()
				inFlight[name]--
				mu.Unlock()
			}()

			// Each request takes 0 to 300 ms and 1 in 50 fails, by its number.
			n := requests.Add(1)
			random := rand.New(rand.NewPCG(n, seed))
			select {
			case <-time.After(time.Duration(random.IntN(300)) * time.Millisecond):
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			if strings.HasPrefix(name, "gtfs") && random.IntN(50) == 0 {
				failed.Add(1)
				return &http.Response{StatusCode: 503, Status: "503 Service Unavailable", Body: http.NoBody}, nil
			}

			now := h.clock.seconds()
			switch name {
			case "gtfs":
				// Open at the 25s poll and closed again before the retry.
				kind := phase(24500*time.Millisecond, 1)
				return respondBytes(body(fmt.Sprint(kind, now), func() []byte { return restamp(kind, now) })), nil
			case "gtfs-ace":
				// Open at the 50s poll and still open at the retry, which comes up short.
				gap := phase(49500*time.Millisecond, 6) == "partial"
				return respondBytes(body(fmt.Sprint("ace", gap, now), func() []byte { return lettered(gap, now) })), nil
			case "subway-alerts.json":
				return respondBytes([]byte(`{"entity":[{"id":"a","alert":{}}]}`)), nil
			case "nyct_ene.json", "nyct_ene_equipments.json":
				return respondBytes([]byte(`[{"station":"125 St","equipment":"EL1","equipmentno":"EL1"}]`)), nil
			}
			return respondFeed(snapshotAt(now, lines{name, 2})), nil
		})

		// fingerprint reads a result the way the tools will (struct fields,
		// getters, extension fields) and reduces what the protection could
		// touch to a number: which entities there are, and every trip's and
		// stop's schedule relationship.
		fingerprint := func(data *Data) uint64 {
			sum := uint64(14695981039346656037)
			mix := func(n uint64) { sum = (sum ^ n) * 1099511628211 }
			text := func(s string) {
				for i := 0; i < len(s); i++ {
					mix(uint64(s[i]))
				}
				mix(0xff)
			}
			relationship := func(set bool, value int32) {
				if set {
					mix(uint64(value) + 1)
				} else {
					mix(0)
				}
			}
			for i, e := range data.Entity {
				text(e.GetId())
				if trip := e.GetTripUpdate().GetTrip(); trip != nil {
					relationship(trip.ScheduleRelationship != nil, int32(trip.GetScheduleRelationship()))
					if i%16 == 0 && proto.HasExtension(trip, gtfsrt.E_NyctTripDescriptor) {
						text(proto.GetExtension(trip, gtfsrt.E_NyctTripDescriptor).(*gtfsrt.NyctTripDescriptor).GetTrainId())
					}
				}
				for _, stop := range e.GetTripUpdate().GetStopTimeUpdate() {
					relationship(stop.ScheduleRelationship != nil, int32(stop.GetScheduleRelationship()))
				}
				if v := e.GetVehicle(); v != nil {
					relationship(v.CurrentStatus != nil, int32(v.GetCurrentStatus()))
				}
			}
			mix(uint64(data.FeedStatus.Successful))
			return sum
		}

		// check is what must hold for every result.
		check := func(data *Data) error {
			if data.Header == nil || data.FeedStatus.Successful+data.FeedStatus.Failed != 8 ||
				data.FeedStatus.Failed != len(data.FeedStatus.FailedFeeds)+len(data.FeedStatus.StaleFeeds) {
				return fmt.Errorf("inconsistent result: %+v", data.FeedStatus)
			}
			if len(data.FeedStatus.FailedFeeds) > 0 {
				// A feed can only be missing if it failed before it ever succeeded.
				return nil
			}
			if n3, n5 := count(data, "3"), count(data, "5"); n3 != 19 || n5 != 10 {
				return fmt.Errorf("the gap was published: %d trains on the 3 and %d on the 5, want 19 and 10", n3, n5)
			}
			// 30 A trains, or what is left of them while a gap is held back:
			// nothing withdrawn on the A itself, so still 30.
			if nA := count(data, "A"); nA != 30 {
				return fmt.Errorf("the gap was published: %d trains on the A, want 30", nA)
			}
			// The C loses its canceled trip while the gap is held back.
			if nC := count(data, "C"); nC != 40 && nC != 39 {
				return fmt.Errorf("%d trains on the C, want 40 or 39", nC)
			}
			return nil
		}

		ctx, stop := context.WithCancel(context.Background())
		h.svc.StartPolling(ctx)

		var (
			wg                           sync.WaitGroup
			calls, gaveUp, results, held atomic.Int64
		)
		for c := range callers {
			wg.Go(func() {
				random := rand.New(rand.NewPCG(uint64(c), seed+0xca11e5))
				type kept struct {
					data *Data
					sum  uint64
				}
				var keep []kept
				for time.Since(began) < duration {
					time.Sleep(time.Duration(random.IntN(2500)) * time.Millisecond)
					callCtx, cancel := context.Background(), context.CancelFunc(func() {})
					if random.IntN(8) == 0 { // an impatient caller
						callCtx, cancel = context.WithTimeout(context.Background(), time.Duration(random.IntN(150))*time.Millisecond)
					}
					data, err := h.svc.FetchMTAData(callCtx, random.IntN(25) == 0)
					cancel()
					calls.Add(1)
					if errors.Is(err, context.DeadlineExceeded) {
						gaveUp.Add(1)
						continue
					}
					if err != nil {
						t.Errorf("caller %d at %v: %v", c, time.Since(began), err)
						return
					}
					if err := check(data); err != nil {
						t.Errorf("caller %d at %v: %v", c, time.Since(began), err)
						return
					}
					results.Add(1)
					if count(data, "C") == 39 {
						held.Add(1) // a result with the protection's markers in it
					}
					// Keep some results and make sure they still read the same later.
					keep = append(keep, kept{data, fingerprint(data)})
					if len(keep) > 6 {
						keep = keep[1:]
					}
					if k := keep[random.IntN(len(keep))]; fingerprint(k.data) != k.sum {
						t.Errorf("caller %d at %v: a result changed after it was returned", c, time.Since(began))
						return
					}
				}
				for _, k := range keep {
					if fingerprint(k.data) != k.sum {
						t.Errorf("caller %d: a result changed after it was returned", c)
					}
				}
			})
		}
		// The JSON feeds are called from many goroutines too.
		for c := range 4 {
			wg.Go(func() {
				random := rand.New(rand.NewPCG(uint64(c), seed+0x150a))
				for time.Since(began) < duration {
					time.Sleep(time.Duration(random.IntN(4000)) * time.Millisecond)
					alerts, err := h.svc.FetchMTAAlerts(context.Background())
					if err != nil || len(alerts.Entity) != 1 || alerts.Entity[0].Alert == nil {
						t.Errorf("alerts: %v, %v", alerts, err)
					}
					outages, err := h.svc.FetchEquipmentOutages(context.Background())
					if err != nil || len(outages) != 1 || !outages[0].Equipment.Is("EL1") {
						t.Errorf("outages: %v, %v", outages, err)
					}
					equipment, err := h.svc.FetchEquipmentList(context.Background())
					if err != nil || len(equipment) != 1 || !equipment[0].EquipmentNo.Is("EL1") {
						t.Errorf("equipment: %v, %v", equipment, err)
					}
				}
			})
		}
		wg.Wait()
		time.Sleep(5 * time.Second) // let a refresh that is in flight finish
		stop()
		h.svc.Close()
		synctest.Wait()

		events := h.info.String()
		detected, recovered := strings.Count(events, `"event":"feed_drop_detected"`), strings.Count(events, `"event":"feed_recovered"`)
		t.Logf("%v of service: %d calls (%d gave up), %d upstream requests (%d failed); %d drops detected, %d recovered, %d retries short, %d retries failed; %d results carried withdrawal markers",
			duration, calls.Load(), gaveUp.Load(), h.mta.requests(), failed.Load(), detected, recovered,
			strings.Count(events, `"event":"feed_retry_short"`), strings.Count(events, `"event":"feed_retry_failed"`), held.Load())

		// The run must have exercised what it is about.
		cycles := int(duration / cycle)
		// (A gap that opened just before the end may still be held back.)
		if detected < cycles || recovered < detected-1 {
			t.Errorf("%d drops detected and %d recovered in %d cycles of two gaps each", detected, recovered, cycles)
		}
		if strings.Contains(events, "feed_protection_expired") || strings.Contains(events, `"protected":false`) {
			t.Errorf("a gap was accepted:\n%s", events)
		}
		if held.Load() == 0 || gaveUp.Load() == 0 || failed.Load() == 0 {
			t.Errorf("not exercised: %d held results, %d callers gave up, %d requests failed", held.Load(), gaveUp.Load(), failed.Load())
		}
		// One refresh at a time: a feed is requested by one refresh, plus at
		// most the one retry of a protected feed.
		for name, n := range most {
			limit := 1
			if name == "gtfs" || name == "gtfs-ace" {
				limit = 2
			}
			if name == "nyct_ene_equipments.json" {
				continue // not single-flight: concurrent callers each make a request
			}
			if n > limit {
				t.Errorf("%d requests for %s were in flight at once, want at most %d", n, name, limit)
			}
		}
		// The 30-second JSON caches held: about one request per 30 seconds.
		for _, name := range []string{"subway-alerts.json", "nyct_ene.json"} {
			if n := h.mta.requestsFor(name); n > int(duration/(30*time.Second))+1 {
				t.Errorf("%d requests for %s in %v", n, name, duration)
			}
		}
	})
}
