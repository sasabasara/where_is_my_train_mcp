package feeds

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/gtfsrt"
	"whereismytrain/internal/jsx"
)

// Small direct tests of the pure functions. Their behaviour as a whole is
// compared with the TypeScript in TestProtectionCases.

func counts(pairs ...any) *lineCounts {
	c := jsx.NewOMap[lineKey, int]()
	for i := 0; i < len(pairs); i += 2 {
		c.Set(lineKey{id: pairs[i].(string), set: true}, pairs[i+1].(int))
	}
	return c
}

func TestSuspiciousDrop(t *testing.T) {
	cases := []struct {
		name          string
		before, after *lineCounts
		want          bool
	}{
		// In total: at least 10 trips fewer and no more than 85% left.
		{"60 to 50", counts("6", 60), counts("6", 50), true},
		{"60 to 51: only 9 fewer", counts("6", 60), counts("6", 51), false},
		{"100 to 90: 90% left", counts("6", 100), counts("6", 90), false},
		{"100 to 85", counts("6", 100), counts("6", 85), true},
		// On one line: at least 5 trips fewer and no more than half left.
		{"a line from 10 to 5 while the total holds", counts("3", 10, "6", 90), counts("3", 5, "6", 95), true},
		{"a line from 9 to 5: only 4 fewer", counts("3", 9, "6", 90), counts("3", 5, "6", 94), false},
		{"a line from 11 to 6: more than half left", counts("3", 11, "6", 90), counts("3", 6, "6", 95), false},
		{"a line of 5 gone", counts("3", 5, "6", 90), counts("6", 95), true},
		{"a line of 4 gone", counts("3", 4, "6", 90), counts("6", 94), false},
		{"growth", counts("3", 5), counts("3", 50, "6", 10), false},
		{"nothing before", counts(), counts("3", 5), false},
		{"nothing at all", counts(), counts(), false},
	}
	for _, c := range cases {
		if got := suspiciousDrop(c.before, c.after); got != c.want {
			t.Errorf("%s: suspiciousDrop = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestTripKey(t *testing.T) {
	entity := func(id string, trip *gtfsrt.TripDescriptor) *gtfsrt.FeedEntity {
		return &gtfsrt.FeedEntity{Id: proto.String(id), TripUpdate: &gtfsrt.TripUpdate{Trip: trip}}
	}
	cases := []struct {
		entity *gtfsrt.FeedEntity
		want   string // what the TypeScript tripKey returns
	}{
		{entity("000001", &gtfsrt.TripDescriptor{RouteId: proto.String("3"), TripId: proto.String("075950_3..S"), StartDate: proto.String("20261011"), StartTime: proto.String("12:39:30")}),
			`["3","075950_3..S","20261011","12:39:30"]`},
		{entity("000002", &gtfsrt.TripDescriptor{TripId: proto.String("075950_3..S")}), `[null,"075950_3..S",null,null]`},
		{entity("000003", &gtfsrt.TripDescriptor{TripId: proto.String("a\"b"), RouteId: proto.String("")}), `["","a\"b",null,null]`},
		{entity("000004", &gtfsrt.TripDescriptor{RouteId: proto.String("3")}), "entity:000004"},
		{entity("000005", &gtfsrt.TripDescriptor{TripId: proto.String(""), RouteId: proto.String("3")}), "entity:000005"},
		{&gtfsrt.FeedEntity{Id: proto.String("000006"), Vehicle: &gtfsrt.VehiclePosition{}}, "entity:000006"},
	}
	for _, c := range cases {
		if got := tripKey(c.entity); got != c.want {
			t.Errorf("tripKey = %s, want %s", got, c.want)
		}
	}
}

func TestTripCounts(t *testing.T) {
	const now = 1_791_745_140_000 // ms
	seconds := int64(now / 1000)
	at := func(times ...int64) []*gtfsrt.TripUpdate_StopTimeUpdate {
		var stops []*gtfsrt.TripUpdate_StopTimeUpdate
		for _, tm := range times {
			stops = append(stops, &gtfsrt.TripUpdate_StopTimeUpdate{Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Time: proto.Int64(tm)}})
		}
		return stops
	}
	trip := func(id, route string, stops []*gtfsrt.TripUpdate_StopTimeUpdate) *gtfsrt.FeedEntity {
		descriptor := &gtfsrt.TripDescriptor{TripId: proto.String(id)}
		if route != "-" {
			descriptor.RouteId = proto.String(route)
		}
		return &gtfsrt.FeedEntity{Id: proto.String("e-" + id), TripUpdate: &gtfsrt.TripUpdate{Trip: descriptor, StopTimeUpdate: stops}}
	}
	canceledTrip := trip("c", "GS", at(seconds+60))
	canceledTrip.TripUpdate.Trip.ScheduleRelationship = canceled()
	deleted := trip("d", "GS", at(seconds+60))
	deleted.IsDeleted = proto.Bool(true)
	notDeleted := trip("n", "GS", at(seconds+60))
	notDeleted.IsDeleted = proto.Bool(false)
	scheduled := trip("s", "GS", at(seconds+60))
	scheduled.TripUpdate.Trip.ScheduleRelationship = gtfsrt.TripDescriptor_SCHEDULED.Enum()

	f := &feed{entity: []*gtfsrt.FeedEntity{
		trip("1", "GS", at(seconds+60)),
		trip("2", "6", at(seconds-60, seconds+1)), // still has a stop to make
		trip("3", "6", at(seconds-60, seconds)),   // its last stop is now: over
		trip("4", "6", at(seconds-60)),            // over
		trip("5", "6", nil),                       // no times: counted
		trip("6", "6", []*gtfsrt.TripUpdate_StopTimeUpdate{{StopId: proto.String("635N")}}), // no times: counted
		trip("1", "GS", at(seconds+90)),              // the same trip again: counted once
		trip("7", "-", at(seconds+60)),               // no route_id
		trip("8", "", at(seconds+60)),                // empty route_id: its own line
		trip("9", "3", at(0)),                        // time 0 is a time: over
		canceledTrip, deleted, notDeleted, scheduled, // GS: only the last two count
		{Id: proto.String("v"), Vehicle: &gtfsrt.VehiclePosition{}}, // not a trip update
	}}
	got := string(jsx.MustMarshal(countsObject(tripCounts(f, now))))
	// Object.fromEntries of the TypeScript Map: number-like keys first, then
	// first-seen order; the trip without route_id is under "undefined".
	if want := `{"6":3,"GS":3,"undefined":1,"":1}`; got != want {
		t.Errorf("counts = %s, want %s", got, want)
	}
}

func TestApplyWithdrawalsLeavesPublishedDataAlone(t *testing.T) {
	previous := &feed{entity: snapshotAt(1000, lines{"3", 4}).Entity, header: &gtfsrt.FeedHeader{}, fetchedAt: 5}
	before := make([]*gtfsrt.FeedEntity, len(previous.entity))
	for i, e := range previous.entity {
		before[i] = proto.Clone(e).(*gtfsrt.FeedEntity)
	}
	incoming := &feed{entity: snapshotAt(1001, lines{"3", 4}).Entity}
	incoming.entity[0].TripUpdate.StopTimeUpdate[0].ScheduleRelationship = skipped()
	incoming.entity[1].TripUpdate.StopTimeUpdate[0].ScheduleRelationship = noData()
	incoming.entity[1].TripUpdate.StopTimeUpdate[1].Arrival = nil
	incoming.entity[2].TripUpdate.Trip.ScheduleRelationship = canceled()

	result := applyWithdrawals(previous, incoming)

	if result.header != previous.header || result.fetchedAt != previous.fetchedAt {
		t.Error("the fallback keeps the previous header and fetch time")
	}
	if len(result.entity) != 3 {
		t.Fatalf("%d entities, want 3: the canceled trip is gone", len(result.entity))
	}
	// 3-0 and 3-1 got markers: new messages. 3-3 is untouched: the same message.
	if result.entity[0] == previous.entity[0] || result.entity[1] == previous.entity[1] {
		t.Error("an entity with a marker must be a copy")
	}
	if result.entity[2] != previous.entity[3] {
		t.Error("an untouched entity is shared, not copied")
	}
	if got := relationship(result.entity[0].TripUpdate.StopTimeUpdate[0]) + " " + relationship(result.entity[0].TripUpdate.StopTimeUpdate[1]); got != "SKIPPED undefined" {
		t.Errorf("3-0 stops: %s", got)
	}
	// NO_DATA with no later timing information runs to the end of the trip.
	if got := relationship(result.entity[1].TripUpdate.StopTimeUpdate[0]) + " " + relationship(result.entity[1].TripUpdate.StopTimeUpdate[1]); got != "NO_DATA NO_DATA" {
		t.Errorf("3-1 stops: %s", got)
	}
	for i, e := range previous.entity {
		if !proto.Equal(e, before[i]) {
			t.Errorf("previous entity %d was modified:\n got %v\nwant %v", i, e, before[i])
		}
	}
}
