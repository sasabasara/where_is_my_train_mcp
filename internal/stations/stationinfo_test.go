package stations

// Port of src/services/stationInfoService.test.ts, case by case (same names).

import (
	"maps"
	"slices"
	"testing"
)

// fixtureService is the beforeAll of the TypeScript test: setStations(rows)
// with src/__fixtures__/stations.json.
func fixtureService(t *testing.T) (*Service, []map[string]any) {
	t.Helper()
	rows := fixtureStationRows(t)
	s := New(newTestEnv(t).env)
	if err := s.SetStations(rows); err != nil {
		t.Fatal(err)
	}
	return s, rows
}

func TestSetStations(t *testing.T) {
	// describe('setStations')
	t.Run(`treats the dataset's "NaN" text as missing`, func(t *testing.T) {
		s, rows := fixtureService(t)
		changed := make([]map[string]any, len(rows))
		for i, r := range rows {
			if r["gtfs_stop_id"] == "B10" {
				r = maps.Clone(r)
				r["ada_notes"] = "NaN"
				r["north_direction_label"] = "NaN"
			}
			changed[i] = r
		}
		if err := s.SetStations(changed); err != nil {
			t.Fatal(err)
		}
		info := s.GetStationInfo("B10")
		if info == nil || info.AccessibilityNotes != nil || info.NorthLabel != "Northbound" || info.SouthLabel != "Downtown" {
			t.Errorf("got %+v", info)
		}
		if err := s.SetStations(rows); err != nil {
			t.Fatal(err)
		}
		if info := s.GetStationInfo("B10"); info == nil || info.NorthLabel != "Uptown" {
			t.Errorf("after restoring the rows: %+v", info)
		}
	})
}

func TestRouteMatchesLine(t *testing.T) {
	// describe('routeMatchesLine')
	t.Run("matches express variants and shuttles", func(t *testing.T) {
		for _, c := range []struct {
			route, line string
			want        bool
		}{
			{"6X", "6", true},
			{"6", "6", true},
			{"GS", "s", true},
			{"SI", "SIR", true},
			{"5", "6", false},
			{"", "6", false}, // routeMatchesLine(undefined, '6')
		} {
			if got := RouteMatchesLine(c.route, c.line); got != c.want {
				t.Errorf("RouteMatchesLine(%q, %q) = %v, want %v", c.route, c.line, got, c.want)
			}
		}
	})
}

func TestRiderLine(t *testing.T) {
	// describe('riderLine')
	t.Run("uses the names riders see, not feed route IDs", func(t *testing.T) {
		for _, c := range []struct {
			route, line string
			express     bool
		}{
			{"FS", "S", false},
			{"GS", "S", false},
			{"H", "S", false},
			{"SI", "SIR", false},
			{"6X", "6", true},
			{"FX", "F", true},
			{"A", "A", false},
		} {
			if line, express := RiderLine(c.route); line != c.line || express != c.express {
				t.Errorf("RiderLine(%q) = %q, %v; want %q, %v", c.route, line, express, c.line, c.express)
			}
		}
		if got := RiderLines([]string{"6X", "FS", "6", "GS", "SI", "2"}); !slices.Equal(got, []string{"2", "6", "S", "SIR"}) {
			t.Errorf("RiderLines = %v", got)
		}
	})
}

func TestStationServesLine(t *testing.T) {
	// describe('stationServesLine')
	t.Run("uses daytime routes, normalizing feed route IDs", func(t *testing.T) {
		s, _ := fixtureService(t)
		timesSqShuttle := s.GetStationInfo("902")
		if timesSqShuttle == nil || s.GetStationInfo("635") == nil {
			t.Fatal("fixture stations missing")
		}
		if !StationServesLine(timesSqShuttle, "GS") {
			t.Error("902 should serve GS")
		}
		if !StationServesLine(s.GetStationInfo("635"), "6X") {
			t.Error("635 should serve 6X")
		}
		if StationServesLine(s.GetStationInfo("635"), "L") {
			t.Error("635 should not serve L")
		}
	})
}

func TestDirections(t *testing.T) {
	// describe('directions')
	s, _ := fixtureService(t)
	label := func(t *testing.T, stopID, want string) {
		t.Helper()
		if got, ok := s.DirectionLabel(stopID); !ok || got != want {
			t.Errorf("DirectionLabel(%q) = %q, %v; want %q", stopID, got, ok, want)
		}
	}
	matches := func(t *testing.T, stopID, requested string, want bool) {
		t.Helper()
		if got := s.DirectionMatches(stopID, requested); got != want {
			t.Errorf("DirectionMatches(%q, %q) = %v, want %v", stopID, requested, got, want)
		}
	}

	t.Run("uses the MTA platform labels", func(t *testing.T) {
		label(t, "725N", "Queens")
		label(t, "725S", "Hudson Yards")
		label(t, "L03S", "Brooklyn")
		if got, ok := s.DirectionLabel("725"); ok || got != "" { // toBeNull()
			t.Errorf("DirectionLabel(725) = %q, %v; want null", got, ok)
		}
	})

	t.Run(`gives terminals the direction trains leave in, never "Last Stop"`, func(t *testing.T) {
		// Coney Island: dataset says S = "Last Stop"; Hudson Yards has it on the departing N platform
		label(t, "D43N", "Manhattan")
		label(t, "D43S", "Manhattan")
		label(t, "726N", "Queens")
		matches(t, "726N", "queens", true)
	})

	t.Run("matches rider phrasing against labels, with north/south fallback", func(t *testing.T) {
		matches(t, "635N", "uptown", true)
		matches(t, "635S", "uptown", false)
		matches(t, "725N", "Queens", true)
		matches(t, "725N", "north", true)
		matches(t, "725N", "uptown", false)
	})

	t.Run(`understands "-bound", "to the ..." and single-letter compass directions`, func(t *testing.T) {
		for _, c := range [][2]string{
			{"Manhattan-bound", "manhattan"},
			{"to the Bronx", "bronx"},
			{"Queens bound", "queens"},
			{"Inbound", "inbound"},
		} {
			if got := NormalizeDirection(c[0]); got != c[1] {
				t.Errorf("NormalizeDirection(%q) = %q, want %q", c[0], got, c[1])
			}
		}
		if got := CompassDirection("N"); got != "N" {
			t.Errorf("CompassDirection(N) = %q", got)
		}
		if got := CompassDirection("southbound"); got != "S" {
			t.Errorf("CompassDirection(southbound) = %q", got)
		}
		if got := CompassDirection("uptown"); got != "" { // toBeNull()
			t.Errorf("CompassDirection(uptown) = %q, want null", got)
		}
		matches(t, "725N", "Queens-bound", true)
		matches(t, "725S", "n", false)
		matches(t, "635N", "bound", false)
	})
}

func TestGetComplexRoutes(t *testing.T) {
	// describe('getComplexRoutes')
	t.Run("unions routes across a complex, numbers first", func(t *testing.T) {
		s, _ := fixtureService(t)
		want := []string{"1", "2", "3", "7", "A", "C", "E", "N", "Q", "R", "S", "W"}
		if got := s.GetComplexRoutes("R16"); !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
}

// ---------------------------------------------------------------------------
// Beyond the TypeScript tests
// ---------------------------------------------------------------------------

// Rows that the dataset does not produce and that cannot be the same as in the
// TypeScript, where the fields simply hold whatever JSON value arrived. These
// pin down what the port does instead (see toStationInfo).
func TestStationRowsOutsideTheDataset(t *testing.T) {
	s := New(newTestEnv(t).env)
	err := s.SetStations([]map[string]any{
		// No complex_id, stop_name, borough: undefined in the TypeScript, "" here
		{"gtfs_stop_id": "X1"},
		// null: the same
		{"gtfs_stop_id": "X2", "complex_id": nil, "stop_name": nil, "borough": nil},
		// Numbers: kept as numbers in the TypeScript, their text here
		{"gtfs_stop_id": 101.0, "complex_id": 611.0, "stop_name": 42.0, "borough": true},
		// ada values that are properties of every JavaScript object: a function in the TypeScript, "none" here
		{"gtfs_stop_id": "X3", "complex_id": "c3", "ada": "constructor"},
		{"gtfs_stop_id": "X4", "complex_id": "c4", "ada": "__proto__"},
	})
	if err != nil {
		t.Fatal(err)
	}

	x1 := s.GetStationInfo("X1")
	if x1 == nil || x1.ComplexID != "" || x1.Name != "" || x1.Borough != "" || len(x1.Routes) != 0 || x1.Accessibility != "none" {
		t.Errorf("X1 = %+v", x1)
	}
	// Stations without a complex are one group by complex ID, as in the TypeScript (Map key undefined)...
	if got := s.GetComplexStations("X1"); len(got) != 2 || got[0].StopID != "X1" || got[1].StopID != "X2" {
		t.Errorf("complex of X1 = %v", got)
	}
	// ...but complexOf sees no complex, so each is its own group when matches are grouped
	if _, ok := s.ComplexOf("X1"); ok {
		t.Error("ComplexOf(X1) should be undefined")
	}

	numbered := s.GetStationInfo("101")
	if numbered == nil || numbered.ComplexID != "611" || numbered.Name != "42" || numbered.Borough != "true" {
		t.Errorf("101 = %+v", numbered)
	}
	for _, id := range []string{"X3", "X4"} {
		if info := s.GetStationInfo(id); info == nil || info.Accessibility != "none" {
			t.Errorf("%s = %+v", id, info)
		}
	}

	// A StationInfo without coordinates is written like JSON.stringify writes NaN
	want := `{"stopId":"X1","complexId":"","name":"","borough":"","routes":[],"northLabel":"Northbound","southLabel":"Southbound","accessibility":"none","accessibilityNotes":null,"lat":null,"lon":null}`
	if got := string(mustMarshal(t, x1)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// StationInfo marshals with the keys and order of the TypeScript object.
func TestStationInfoJSON(t *testing.T) {
	s, _ := fixtureService(t)
	// Node: JSON.stringify(getStationInfo('902')) after setStations(fixture rows)
	want := `{"stopId":"902","complexId":"611","name":"Times Sq-42 St","borough":"M","routes":["S"],"northLabel":"Last Stop","southLabel":"Grand Central","accessibility":"full","accessibilityNotes":null,"lat":40.755983,"lon":-73.986229}`
	if got := string(mustMarshal(t, s.GetStationInfo("902"))); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// Before anything is loaded every lookup answers like the TypeScript module
// does before setStations and ensureDataLoaded.
func TestNothingLoaded(t *testing.T) {
	s := New(newTestEnv(t).env)
	if s.GetStationInfo("R16") != nil {
		t.Error("GetStationInfo should be nil")
	}
	if got := s.GetComplexStations("R16"); got == nil || len(got) != 0 {
		t.Errorf("GetComplexStations = %v", got)
	}
	if got := s.GetComplexRoutes("R16"); got == nil || len(got) != 0 {
		t.Errorf("GetComplexRoutes = %v", got)
	}
	if label, ok := s.DirectionLabel("R16N"); !ok || label != "Northbound" {
		t.Errorf("DirectionLabel(R16N) = %q, %v", label, ok)
	}
	if label, ok := s.DirectionLabel("R16S"); !ok || label != "Southbound" {
		t.Errorf("DirectionLabel(R16S) = %q, %v", label, ok)
	}
	if !s.DirectionMatches("R16N", "north") || !s.DirectionMatches("R16N", "northbound") || s.DirectionMatches("R16N", "uptown") {
		t.Error("DirectionMatches without a station list should use north/south")
	}
	if len(s.GetStopsData()) != 0 || len(s.GetTransfersData()) != 0 || len(s.GetRoutesData()) != 0 {
		t.Error("GTFS rows should be empty")
	}
	if got := s.GetStopName("R16"); got != "R16" {
		t.Errorf("GetStopName = %q", got)
	}
	if s.IsKnownStop("R16") {
		t.Error("IsKnownStop should be false")
	}
	if got := s.FindBestMatches("times sq"); got == nil || len(got) != 0 {
		t.Errorf("FindBestMatches = %v", got)
	}
	if got := s.GroupByComplex(nil); got == nil || len(got) != 0 {
		t.Errorf("GroupByComplex = %v", got)
	}
}
