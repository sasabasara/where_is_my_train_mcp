package feeds

import (
	"context"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/env"
	"whereismytrain/internal/gtfsrt"
)

// TestLive runs the service against the real MTA endpoints. It is skipped
// unless FEEDS_LIVE=1, so the ordinary test run stays offline:
//
//	FEEDS_LIVE=1 go test -run TestLive -v ./internal/feeds/
//
// It checks what the saved fixtures cannot: that the requests as Go sends them
// are answered, that today's feeds decode, and that today's JSON feeds still
// have the keys the typed structs read.
func TestLive(t *testing.T) {
	if os.Getenv("FEEDS_LIVE") == "" {
		t.Skip("set FEEDS_LIVE=1 to call the MTA")
	}
	info, errors := &logBuffer{}, &logBuffer{}
	s := New(&env.Env{
		Now:  time.Now,
		HTTP: &http.Client{Transport: plainAgent{http.DefaultTransport}},
		Log:  env.NewLogger(info, errors),
	})
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t.Run("the eight feeds", func(t *testing.T) {
		started := time.Now()
		data, err := s.FetchMTAData(ctx, false)
		if err != nil {
			t.Fatalf("%v\n%s", err, errors.String())
		}
		took := time.Since(started)
		if data.FeedStatus.Successful != 8 {
			t.Errorf("feedStatus = %+v\n%s", data.FeedStatus, errors.String())
		}
		var trips, unsetRelationship, vehicles, unsetStatus, withNYCT int
		perLine := map[string]int{}
		for _, e := range data.Entity {
			if trip := e.GetTripUpdate().GetTrip(); trip != nil {
				trips++
				perLine[trip.GetRouteId()]++
				if trip.ScheduleRelationship == nil {
					unsetRelationship++
				}
				if proto.HasExtension(trip, gtfsrt.E_NyctTripDescriptor) {
					withNYCT++
				}
			}
			if v := e.GetVehicle(); v != nil {
				vehicles++
				if v.CurrentStatus == nil {
					unsetStatus++
				}
			}
		}
		t.Logf("%d entities in %v: %d trips on %d lines (%d without schedule_relationship, %d with the NYCT extension), %d vehicles (%d without current_status); header timestamp %v old",
			len(data.Entity), took.Round(time.Millisecond), trips, len(perLine), unsetRelationship, withNYCT, vehicles, unsetStatus,
			time.Since(time.Unix(int64(data.Header.GetTimestamp()), 0)).Round(time.Second))
		if trips < 50 || vehicles == 0 || withNYCT == 0 {
			t.Errorf("implausibly little data")
		}

		// The second call is served from the cache.
		started = time.Now()
		again, err := s.FetchMTAData(ctx, false)
		if err != nil || again != data {
			t.Errorf("second call: same result = %v, err = %v", again == data, err)
		}
		t.Logf("second call took %v", time.Since(started))
	})

	// The service's own fetch, and the same feed fetched plainly to compare the
	// typed structs with the raw JSON.
	raw := func(t *testing.T, url string) []byte {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("status %d, err %v", res.StatusCode, err)
		}
		return body
	}
	t.Run("alerts", func(t *testing.T) {
		feed, err := s.FetchMTAAlerts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var withPriority int
		for _, e := range feed.Entity {
			if e.Alert != nil && len(e.Alert.InformedEntity) > 0 && e.Alert.InformedEntity[0].Mercury.SortOrder.Truthy() {
				withPriority++
			}
		}
		t.Logf("%d alerts from the service, %d with a Mercury sort_order", len(feed.Entity), withPriority)
		if len(feed.Entity) == 0 || withPriority == 0 {
			t.Error("implausibly little data")
		}
		compareAlerts(t, raw(t, alertsURL))
	})
	t.Run("equipment outages", func(t *testing.T) {
		rows, err := s.FetchEquipmentOutages(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%d outages from the service", len(rows))
		compareOutages(t, raw(t, equipmentOutagesURL))
	})
	t.Run("equipment list", func(t *testing.T) {
		rows, err := s.FetchEquipmentList(ctx)
		if err != nil || len(rows) < 100 {
			t.Fatalf("%d rows, err = %v\n%s", len(rows), err, errors.String())
		}
		t.Logf("%d rows from the service", len(rows))
		compareEquipment(t, raw(t, equipmentListURL))
	})
	if logged := errors.String(); logged != "" {
		t.Errorf("the service logged errors:\n%s", logged)
	}
}

// plainAgent sends the test's requests under Go's default User-Agent rather
// than the server's own, so that a run from a developer's machine is not
// mistaken for the server. Everything else about the request is the service's.
type plainAgent struct{ next http.RoundTripper }

func (p plainAgent) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Del("User-Agent")
	return p.next.RoundTrip(req)
}
