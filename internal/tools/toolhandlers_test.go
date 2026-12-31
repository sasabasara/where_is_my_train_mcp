package tools

// The tool handlers, case by case.

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/compat"
	"whereismytrain/internal/gtfsrt"
	"whereismytrain/internal/stations"
)

// Snapshots of the live MTA feeds captured 2026-09-24 00:36 UTC (8:36pm ET, Wednesday)
const alertsCapturedAtMs = 1790210217 * 1000 // the header timestamp of the alerts fixture

// routeTrip is a trip of which only the line is known.
func routeTrip(routeID string) *gtfsrt.FeedEntity {
	return &gtfsrt.FeedEntity{TripUpdate: &gtfsrt.TripUpdate{Trip: &gtfsrt.TripDescriptor{RouteId: proto.String(routeID)}}}
}

// toolWorld is a world with the alert, outage and equipment fixtures, one
// station and the routes of static GTFS, and feeds with two L trips, an A trip
// and a 42 St shuttle trip while the G feed is down. With trips given, those are
// the feed instead and every feed is up.
func toolWorld(t *testing.T, trips ...[]*gtfsrt.FeedEntity) *world {
	t.Helper()
	w := newWorld(t, alertsCapturedAtMs)
	w.serveJSON(alertsURL, fixture(t, "subway-alerts.json"))
	w.serveJSON(outagesURL, fixture(t, "ene-outages.json"))
	w.serveJSON(equipmentURL, fixture(t, "ene-equipments.json"))
	// Every route ID of routes.txt; two with their real rows (2026-10-11)
	var routes []stations.Route
	for _, id := range strings.Fields("A C E D F FX M G J Z N Q R W GS FS H 1 2 3 4 5 6 6X 7 7X SI") {
		routes = append(routes, stations.Route{RouteID: id})
	}
	w.stations.SetGTFSData(
		[]stations.Stop{{StopID: "S22", StopName: "New Dorp", LocationType: "1", StopLat: "0", StopLon: "0"}},
		nil,
		append(routes, []stations.Route{
			{RouteID: "B", RouteShortName: "B", RouteLongName: "6 Avenue Express", RouteDesc: "Trains operate, weekdays only, between 145 St, Manhattan, and Brighton Beach, Brooklyn."},
			{RouteID: "L", RouteShortName: "L", RouteLongName: "14 St-Canarsie Local", RouteDesc: "Trains operate between 8 Av, Manhattan, and Canarsie-Rockaway Pkwy, Brooklyn."},
		}...),
	)
	w.stations.MarkStationInfoLoaded()
	if len(trips) > 0 {
		w.serveFeeds(trips[0])
	} else {
		w.serveFeeds([]*gtfsrt.FeedEntity{routeTrip("L"), routeTrip("L"), routeTrip("A"), routeTrip("GS")}, "g")
	}
	return w
}

func feedOf(entities ...*gtfsrt.FeedEntity) []*gtfsrt.FeedEntity {
	if entities == nil {
		return []*gtfsrt.FeedEntity{}
	}
	return entities
}

func mustMatch(t *testing.T, pattern, text string) {
	t.Helper()
	if !regexp.MustCompile(pattern).MatchString(text) {
		t.Errorf("%q does not match /%s/", text, pattern)
	}
}

func mustNotMatch(t *testing.T, pattern, text string) {
	t.Helper()
	if regexp.MustCompile(pattern).MatchString(text) {
		t.Errorf("%q matches /%s/", text, pattern)
	}
}

func TestEveryResponse(t *testing.T) {
	t.Run("says the data comes from MTA feeds and may not be real time (MTA terms)", func(t *testing.T) {
		w := toolWorld(t)
		for _, result := range []answer{w.call("service_status", obj{}), w.call("elevator_and_escalator_status", obj{})} {
			equal(t, result.Metadata["source"], "MTA data feeds; may not be real time")
		}
	})
}

func TestServiceDisruptions(t *testing.T) {
	t.Run("reports disruption when active delays/suspensions exist", func(t *testing.T) {
		data := toolWorld(t).call("service_disruptions", obj{}).Data
		equal(t, at(data, "systemStatus"), "disrupted")
		match(t, at(data, "counts"), obj{"total": 3, "critical": 1, "major": 1, "minor": 1, "planned": 0})
		match(t, at(data, "disruptions", 0), obj{"lines": list{"2", "5"}, "severity": "CRITICAL", "alertType": "Part Suspended"})
	})

	t.Run("filters by line", func(t *testing.T) {
		data := toolWorld(t).call("service_disruptions", obj{"line": "c"}).Data
		if n := len(items(t, at(data, "disruptions"))); n != 1 {
			t.Fatalf("%d disruptions, want 1", n)
		}
		match(t, at(data, "disruptions", 0), obj{"lines": list{"A", "C", "F"}, "severity": "MAJOR", "category": "DELAYS"})
		equal(t, at(data, "disruptions", 0, "activeUntil"), "2026-09-23T20:45:00-04:00")
	})

	t.Run("resolves affected stop IDs to station names", func(t *testing.T) {
		data := toolWorld(t).call("service_disruptions", obj{"line": "SI"}).Data
		equal(t, at(data, "disruptions", 0, "affectedStations"), list{"New Dorp"})
		equal(t, at(data, "systemStatus"), "service_changes")
	})

	t.Run("matches a location the way riders type station names", func(t *testing.T) {
		w := toolWorld(t)
		jay := w.call("service_disruptions", obj{"location": "Jay Street-MetroTech"}).Data
		equal(t, pluck(t, at(jay, "disruptions"), "lines"), list{list{"A", "C", "F"}})

		flatbush := w.call("service_disruptions", obj{"location": "flatbush avenue"}).Data
		equal(t, pluck(t, at(flatbush, "disruptions"), "lines"), list{list{"2", "5"}})

		// Word starts only: "rooklyn" is not "Brooklyn"
		equal(t, w.call("service_disruptions", obj{"location": "rooklyn"}).IsError, true)
	})

	t.Run("refuses a location nobody knows instead of calling service there normal", func(t *testing.T) {
		w := toolWorld(t)
		for _, location := range []string{"asdfgh", "times sqare", " Narnia "} {
			result := w.call("service_disruptions", obj{"location": location})
			equal(t, result.IsError, true)
			equal(t, result.Status, "error")
			equal(t, result.Data, obj{"query": location})
			equal(t, result.Message, `"`+location+`" doesn't match any station or borough, so service there can't be checked. Check the name with find_station, or leave out location for the whole system.`)
		}
		// Whatever line it is asked for
		equal(t, w.call("service_disruptions", obj{"location": "asdfgh", "line": "L"}).IsError, true)
	})

	t.Run("answers for a station or borough without disruptions", func(t *testing.T) {
		w := toolWorld(t)
		w.serveJSON(alertsURL, obj{"entity": list{}})
		for _, location := range []string{"New Dorp", "dorp", "NEW", "Manhattan", "brooklyn", "Queens", "bronx", "The Bronx", "Staten Island"} {
			result := w.call("service_disruptions", obj{"location": location})
			equal(t, result.IsError, false)
			match(t, result.Data, obj{"systemStatus": "normal", "filteredLocation": location, "disruptions": list{}})
			equal(t, result.Message, "Service disruption analysis for "+location)
		}
		// The end of a word is not a match
		equal(t, w.call("service_disruptions", obj{"location": "orp"}).IsError, true)
		// Nothing left after normalizing: not a place, so nothing to refuse
		for _, location := range []string{"", "  ", "."} {
			equal(t, w.call("service_disruptions", obj{"location": location}).IsError, false)
		}
	})

	t.Run("loads station data before refusing a location", func(t *testing.T) {
		w := newWorld(t, alertsCapturedAtMs) // nothing loaded, and static GTFS cannot be fetched
		w.serveJSON(alertsURL, obj{"entity": list{}})
		result := w.call("service_disruptions", obj{"location": "times sq"})
		equal(t, result.IsError, true)
		equal(t, result.Message, "Service disruption analysis temporarily unavailable.")
		// A borough can be recognised without it
		equal(t, w.call("service_disruptions", obj{"location": "queens"}).IsError, false)
	})

	t.Run("keeps the disruptions that mention a place that is no station", func(t *testing.T) {
		result := toolWorld(t).call("service_disruptions", obj{"location": "flatbush avenue"}) // the only station is New Dorp
		equal(t, result.IsError, false)
		equal(t, at(result.Data, "counts", "total"), 1)
	})

	t.Run("shortens long descriptions in the system-wide overview only", func(t *testing.T) {
		w := toolWorld(t)
		overview := w.call("service_disruptions", obj{})
		var twoFive any
		for _, d := range items(t, at(overview.Data, "disruptions")) {
			if strings.Contains(strings.Join(strs(t, at(d, "lines")), ","), "2") {
				twoFive = d
				break
			}
		}
		equal(t, at(overview.Data, "descriptionsShortened"), true)
		description, _ := at(twoFive, "description").(string)
		if n := compat.Len(description); n > 301 || n == 0 {
			t.Errorf("shortened description has %d characters, want 1-301", n)
		}
		if !strings.HasSuffix(description, "…") {
			t.Errorf("description does not end with an ellipsis: %q", description)
		}
		mustMatch(t, `descriptions shortened`, overview.Message)

		line := w.call("service_disruptions", obj{"line": "2"}).Data
		equal(t, at(line, "descriptionsShortened"), false)
		full, _ := at(line, "disruptions", 0, "description").(string)
		if compat.Len(full) <= 300 {
			t.Errorf("full description has %d characters, want more than 300", compat.Len(full))
		}
	})

	t.Run(`says when a line has no trains running instead of "normal" (the B on a weekend)`, func(t *testing.T) {
		result := toolWorld(t, feedOf(routeTrip("L"))).call("service_disruptions", obj{"line": "b"})
		match(t, result.Data, obj{"systemStatus": "no_trains_reported", "trainsRunning": 0})
		pattern, _ := at(result.Data, "servicePattern").(string)
		mustMatch(t, `weekdays only`, pattern)
		mustMatch(t, `No B trains are currently reported by the MTA`, result.Message)
	})

	t.Run(`names an express line as such, so "no 6X trains" is not "no 6 trains"`, func(t *testing.T) {
		result := toolWorld(t, feedOf(routeTrip("6"))).call("service_disruptions", obj{"line": "6X"})
		mustMatch(t, `No 6 express trains are currently reported`, result.Message)
	})

	t.Run(`does not claim "no trains" while a feed is down`, func(t *testing.T) {
		// By default the G feed is down
		data := toolWorld(t).call("service_disruptions", obj{"line": "G"}).Data
		match(t, data, obj{"systemStatus": "normal", "trainsRunning": nil})
	})

	t.Run("reports trains running on a line with no alerts", func(t *testing.T) {
		data := toolWorld(t, feedOf(routeTrip("L"))).call("service_disruptions", obj{"line": "L"}).Data
		match(t, data, obj{"systemStatus": "normal", "trainsRunning": 1})
		equal(t, at(data, "servicePattern"), missingValue)
	})

	t.Run("is normal when a line has no active alerts", func(t *testing.T) {
		data := toolWorld(t).call("service_disruptions", obj{"line": "G"}).Data
		equal(t, at(data, "systemStatus"), "normal")
	})
}

// boroughWorld has one alert in effect per entry: its ID and the lines and stops it names. The
// station list has a few stations of each borough; two of them are called "86 St".
func boroughWorld(t *testing.T, alerts map[string][2][]string) *world {
	t.Helper()
	w := toolWorld(t)
	row := func(id, name, borough, routes string) map[string]any {
		return obj{"gtfs_stop_id": id, "complex_id": id, "stop_name": name, "borough": borough, "daytime_routes": routes}
	}
	if err := w.stations.SetStations([]map[string]any{
		row("626", "86 St", "M", "4 5 6"),
		row("613", "Hunts Point Av", "Bx", "6"),
		row("R44", "86 St", "Bk", "R"),
		row("R24", "City Hall", "M", "R W"),
		row("G08", "Forest Hills-71 Av", "Q", "E F M R"),
		row("S22", "New Dorp", "SI", "SIR"),
	}); err != nil {
		t.Fatal(err)
	}
	entities := list{}
	for id, names := range alerts {
		informed := list{}
		for _, line := range names[0] {
			informed = append(informed, obj{"route_id": line})
		}
		for _, stop := range names[1] {
			informed = append(informed, obj{"stop_id": stop})
		}
		entities = append(entities, obj{"id": id, "alert": obj{
			"informed_entity": informed,
			"header_text":     obj{"translation": list{obj{"language": "en", "text": id}}},
		}})
	}
	w.serveJSON(alertsURL, obj{"entity": entities})
	return w
}

func TestServiceDisruptionsInABorough(t *testing.T) {
	w := boroughWorld(t, map[string][2][]string{
		"SIR delays":             {{"SI"}, nil},
		"New Dorp exit closed":   {{"SI"}, {"S22"}},
		"Forest Hills stairs":    {{"R"}, {"G08N"}},
		"6 delays":               {{"6"}, nil},
		"Bay Ridge stop skipped": {{"R"}, {"R44"}},
		"R to Manhattan skips":   {{"R"}, {"R44"}},
		"unknown stop":           {{"6"}, {"X99"}},
	})
	for location, want := range map[string][]string{
		"staten island": {"New Dorp exit closed", "SIR delays"},
		"Queens":        {"Forest Hills stairs"},
		"bronx":         {"6 delays"},
		"The Bronx":     {"6 delays"},
		" MANHATTAN ":   {"6 delays", "R to Manhattan skips"}, // the second one says so
		"brooklyn":      {"Bay Ridge stop skipped", "R to Manhattan skips"},
	} {
		result := w.call("service_disruptions", obj{"location": location})
		equal(t, result.IsError, false)
		if got := sorted(strs(t, pluck(t, at(result.Data, "disruptions"), "title"))); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", location, got, want)
		}
		match(t, result.Data, obj{"systemStatus": "service_changes", "filteredLocation": location})
		equal(t, result.Message, "Service disruption analysis for "+location)
	}

	t.Run("goes by the words alone without the station list", func(t *testing.T) {
		data := toolWorld(t).call("service_disruptions", obj{"location": "staten island"}).Data
		equal(t, at(data, "counts", "total"), 0)
	})
}

func TestUnknownLine(t *testing.T) {
	const lines = "1 2 3 4 5 6 7 A B C D E F G J L M N Q R S SIR W Z"
	calls := map[string]obj{
		"service_disruptions": {}, "service_status": {}, "subway_alerts": {},
		"next_trains": {"station": "new dorp"}, "station_transfers": {"station": "new dorp"},
	}
	ask := func(w *world, tool, line string) answer {
		args := obj{"line": line}
		for k, v := range calls[tool] {
			args[k] = v
		}
		return w.call(tool, args)
	}
	for tool := range calls {
		t.Run(tool, func(t *testing.T) {
			w := toolWorld(t)
			for _, line := range []string{"X", "ZZ", "8", " x "} {
				result := ask(w, tool, line)
				equal(t, result.IsError, true)
				equal(t, result.Status, "error")
				equal(t, result.Data, obj{"query": line})
				equal(t, result.Message, `"`+line+`" isn't a subway line. Lines: `+lines+".")
			}
			if n := len(w.upstream.requests); n != 0 {
				t.Errorf("%d upstream requests before refusing the line", n)
			}
			for _, line := range []string{"l", " SIR ", "6x", "S", "GS", "si", "FS", "h", "7X", "fx", "6"} {
				if result := ask(w, tool, line); result.IsError {
					t.Errorf("line %q is refused: %s", line, result.Message)
				}
			}
			// A blank line is no line
			for _, line := range []string{"", "  "} {
				if result := ask(w, tool, line); result.IsError {
					t.Errorf("line %q is refused: %s", line, result.Message)
				}
			}
		})
	}

	t.Run("is not refused without route data", func(t *testing.T) {
		w := toolWorld(t)
		w.stations.SetGTFSData(w.stations.GetStopsData(), nil, nil)
		for tool := range calls {
			if result := ask(w, tool, "X"); result.IsError {
				t.Errorf("%s: %s", tool, result.Message)
			}
		}
	})

	t.Run("comes after a missing station and before an unknown one", func(t *testing.T) {
		w := toolWorld(t)
		for _, tool := range []string{"next_trains", "station_transfers"} {
			equal(t, w.call(tool, obj{"line": "X"}).Message, "Please provide a station name or stop_id.")
			mustMatch(t, `^"X" isn't a subway line`, w.call(tool, obj{"line": "X", "station": "asdfgh"}).Message)
		}
	})
}

func TestStationNotFound(t *testing.T) {
	const hint = " For a cross street, address or landmark, use nearest_station with coordinates."

	t.Run("find_station points to nearest_station", func(t *testing.T) {
		result := toolWorld(t).call("find_station", obj{"query": "asdfgh"})
		equal(t, result.IsError, true)
		equal(t, result.Message, `No stations found matching "asdfgh". Try a different spelling or part of the name.`+hint)
	})

	t.Run("so do next_trains, its destination, and station_transfers", func(t *testing.T) {
		w := toolWorld(t)
		for _, c := range []struct {
			tool string
			args obj
			want string
		}{
			{"next_trains", obj{"station": "asdfgh"}, `No stations found matching "asdfgh".` + hint},
			{"next_trains", obj{"station": "new dorp", "to": "asdfgh"}, `Destination not found. No stations found matching "asdfgh".` + hint},
			{"station_transfers", obj{"station": "asdfgh"}, `No stations found matching "asdfgh".` + hint},
			{"next_trains", obj{"stop_id": "X99"}, `No station with stop_id "X99"`},
			{"next_trains", obj{"station": "new dorp", "to_stop_id": "X99"}, `Destination not found. No station with stop_id "X99"`},
			{"station_transfers", obj{"stop_id": "X99"}, `No station with stop_id "X99"`},
		} {
			result := w.call(c.tool, c.args)
			equal(t, result.IsError, true)
			equal(t, result.Message, c.want)
		}
	})
}

func TestSubwayAlerts(t *testing.T) {
	t.Run("returns only active alerts by default, most severe first, with severity set", func(t *testing.T) {
		data := toolWorld(t).call("subway_alerts", obj{}).Data
		equal(t, at(data, "total"), 3)
		equal(t, pluck(t, at(data, "alerts"), "alertType"), list{"Part Suspended", "Delays", "Station Notice"})
		for _, a := range items(t, at(data, "alerts")) {
			if severity, _ := at(a, "severity").(string); severity == "" || at(a, "isActive") != true {
				t.Errorf("alert without severity or not active: %s", show(a))
			}
		}
	})

	t.Run("includes upcoming planned work when active_only is false", func(t *testing.T) {
		data := toolWorld(t).call("subway_alerts", obj{"active_only": false, "category": "PLANNED_WORK"}).Data
		if n := len(items(t, at(data, "alerts"))); n != 1 {
			t.Fatalf("%d alerts, want 1", n)
		}
		match(t, at(data, "alerts", 0), obj{"alertType": "Planned - Suspended", "severity": "PLANNED", "isActive": false})
		equal(t, at(data, "alerts", 0, "activePeriod", "start"), "2026-10-23T23:45:00-04:00")
	})

	t.Run("uses the plain-English text, not the HTML translation", func(t *testing.T) {
		data := toolWorld(t).call("subway_alerts", obj{"line": "A"}).Data
		header, _ := at(data, "alerts", 0, "header").(string)
		mustNotMatch(t, `(?i)<[a-z]`, header)
	})
}

func TestLineNamesRidersUse(t *testing.T) {
	t.Run(`"S" counts the shuttles and "SIR" matches the SI route`, func(t *testing.T) {
		w := toolWorld(t)
		equal(t, at(w.call("service_status", obj{"line": "S"}).Data, "activeTrips"), 1)
		sir := w.call("subway_alerts", obj{"line": "SIR"}).Data
		equal(t, at(sir, "total"), 1)
		equal(t, at(sir, "alerts", 0, "affectedLines"), list{"SIR"})
	})
}

func TestServiceStatus(t *testing.T) {
	t.Run("points to subway_alerts when it shows only the top 3 alerts", func(t *testing.T) {
		w := toolWorld(t)
		// The feed with its first six entities repeated under new IDs (the fixture has four)
		var alertsFeed map[string]any
		fixtureJSON(t, "subway-alerts.json", &alertsFeed)
		entities := alertsFeed["entity"].([]any)
		for i, e := range entities[:min(6, len(entities))] {
			copied := obj{}
			for k, v := range e.(map[string]any) {
				copied[k] = v
			}
			copied["id"] = "copy:" + string(rune('0'+i))
			entities = append(entities, copied)
		}
		alertsFeed["entity"] = entities
		w.serveJSON(alertsURL, alertsFeed)

		result := w.call("service_status", obj{})
		if n, _ := at(result.Data, "activeAlerts").(float64); n <= 3 {
			t.Errorf("activeAlerts = %v, want more than 3", n)
		}
		if n := len(items(t, at(result.Data, "topAlerts"))); n != 3 {
			t.Errorf("%d top alerts, want 3", n)
		}
		note, _ := at(result.Data, "note").(string)
		mustMatch(t, `^Showing the 3 most severe of \d+ alerts; subway_alerts lists them all\.$`, note)
		if !strings.Contains(result.Message, note) {
			t.Errorf("message %q does not contain the note %q", result.Message, note)
		}
	})

	t.Run("says when a line has no trains reported, with the MTA service pattern", func(t *testing.T) {
		result := toolWorld(t, feedOf()).call("service_status", obj{"line": "B"})
		pattern, _ := at(result.Data, "servicePattern").(string)
		mustMatch(t, `weekdays only`, pattern)
		note, _ := at(result.Data, "note").(string)
		mustMatch(t, `No B trains are currently reported by the MTA`, note)
		mustMatch(t, `No B trains are currently reported by the MTA`, result.Message)
	})

	t.Run("has no note when there is nothing to add", func(t *testing.T) {
		data := toolWorld(t).call("service_status", obj{"line": "l"}).Data
		equal(t, at(data, "note"), missingValue)
	})

	t.Run("says when the MTA's data is more than a minute old", func(t *testing.T) {
		for tool, args := range map[string]obj{"service_status": {"line": "l"}, "next_trains": {"station": "new dorp"}} {
			for age, late := range map[time.Duration]bool{45 * time.Second: false, 90 * time.Second: true} {
				w := toolWorld(t)
				w.advance(age) // the feeds were stamped before this
				data := w.call(tool, args).Data
				note, _ := at(data, "note").(string)
				if got := strings.Contains(note, "more than a minute old"); got != late {
					t.Errorf("%s with data %v old: note %q", tool, age, note)
				}
				if got := !reflect.DeepEqual(at(data, "delayedFeeds"), missingValue); got != late {
					t.Errorf("%s with data %v old: delayedFeeds %v", tool, age, at(data, "delayedFeeds"))
				}
			}
		}
	})

	t.Run("filters trips and alerts by line and surfaces failed feeds", func(t *testing.T) {
		data := toolWorld(t).call("service_status", obj{"line": "l"}).Data
		match(t, data, obj{"line": "L", "activeTrips": 2, "activeAlerts": 0, "unavailableFeeds": list{"g"}})
	})
}

func TestElevatorAndEscalatorStatus(t *testing.T) {
	t.Run("defaults to current outages only", func(t *testing.T) {
		data := toolWorld(t).call("elevator_and_escalator_status", obj{}).Data
		equal(t, at(data, "total"), 3)
		for _, status := range pluck(t, at(data, "outages"), "status") {
			equal(t, status, "Currently Out")
		}
	})

	t.Run("filters by equipment type and outage timing", func(t *testing.T) {
		w := toolWorld(t)
		escalators := w.call("elevator_and_escalator_status", obj{"equipment_type": "escalator"}).Data
		equal(t, pluck(t, at(escalators, "outages"), "equipmentId"), list{"ES101"})

		upcoming := w.call("elevator_and_escalator_status", obj{"outage_type": "upcoming"}).Data
		equal(t, pluck(t, at(upcoming, "outages"), "status"), list{"Upcoming Work", "Upcoming Work"})
	})

	t.Run("matches station names the way riders type them", func(t *testing.T) {
		data := toolWorld(t).call("elevator_and_escalator_status", obj{"station": "34th st hudson yards"}).Data
		equal(t, pluck(t, at(data, "outages"), "station"), list{"34 St-Hudson Yards"})
	})

	t.Run(`matches whole words only ("25th st" is not 125 St)`, func(t *testing.T) {
		w := toolWorld(t)
		w.stations.SetGTFSData([]stations.Stop{{StopID: "R35", StopName: "25 St", LocationType: "1"}}, nil, nil)
		result := w.call("elevator_and_escalator_status", obj{"station": "25th st", "outage_type": "all"})
		equal(t, result.IsError, false)
		equal(t, at(result.Data, "total"), 0)
		equal(t, at(result.Data, "equipmentListed"), list{})
		mustMatch(t, `No elevators or escalators are listed at any station matching "25th st"`, result.Message)
		if strings.Contains(result.Message, "not accessible") {
			t.Error(result.Message)
		}
	})

	t.Run(`lists the equipment at matching stations, so 0 outages is not read as "no elevators"`, func(t *testing.T) {
		result := toolWorld(t).call("elevator_and_escalator_status", obj{"station": "125 st", "equipment_type": "elevator"})
		equal(t, at(result.Data, "total"), 0) // its elevator outage is upcoming, not current
		equal(t, at(result.Data, "equipmentListed"), list{
			obj{"station": "125 St", "lines": "1", "elevators": 0, "escalators": 1},
			obj{"station": "125 St", "lines": "A/C/B/D", "elevators": 2, "escalators": 0},
		})
		mustMatch(t, `Found 0 equipment outages at stations matching "125 st"`, result.Message)
	})

	t.Run("says how to see the rest when it lists only some of the outages", func(t *testing.T) {
		w := toolWorld(t)
		outages := make(list, 26)
		for i := range outages {
			outages[i] = obj{"station": "New Dorp", "equipmenttype": "EL", "isupcomingoutage": "N", "ADA": "N"}
		}
		w.serveJSON(outagesURL, outages)
		result := w.call("elevator_and_escalator_status", obj{})
		match(t, result.Data, obj{"total": 26, "returned": 25})
		equal(t, result.Message, "Found 26 equipment outages (showing 25; narrow with station, equipment_type or ada_only to see the rest)")

		w = toolWorld(t)
		w.serveJSON(outagesURL, outages[:25])
		equal(t, w.call("elevator_and_escalator_status", obj{}).Message, "Found 25 equipment outages")
	})

	t.Run("includes return estimate and the MTA alternative route", func(t *testing.T) {
		data := toolWorld(t).call("elevator_and_escalator_status", obj{"station": "queensbridge"}).Data
		match(t, at(data, "outages", 0), obj{"equipmentId": "EL407", "estimatedReturn": "2026-09-24T06:00:00-04:00"})
		if _, isString := at(data, "outages", 0, "alternativeRoute").(string); !isString {
			t.Errorf("alternativeRoute is %s, want a string", show(at(data, "outages", 0, "alternativeRoute")))
		}
	})
}

func TestUnknownEquipmentStation(t *testing.T) {
	w := toolWorld(t)
	for _, name := range []string{"Narnia", "Nwe Dorpp"} {
		result := w.call("elevator_and_escalator_status", obj{"station": name})
		equal(t, result.IsError, true)
		equal(t, result.Data, obj{"query": name})
		mustMatch(t, "find_station", result.Message)
		if strings.Contains(result.Message, "not accessible") {
			t.Error(result.Message)
		}
	}
}

func TestNearestRejectsUnknownLine(t *testing.T) {
	result := toolWorld(t).call("nearest_station", obj{"lat": 40.7, "lon": -74, "service_filter": list{"L", "ZZ"}})
	equal(t, result.IsError, true)
	equal(t, result.Data, obj{"query": "ZZ"})
}
