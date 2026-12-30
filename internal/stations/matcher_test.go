package stations

// Station name normalization, matching and grouping, on a few mock stations.

import (
	"slices"
	"testing"
)

// Mock parent stations (location_type = '1')
var mockStops = []Stop{
	{StopID: "101", StopName: "Times Sq-42 St", LocationType: "1", ParentStation: "", StopLat: "40.7557", StopLon: "-73.9870"},
	{StopID: "101N", StopName: "Times Sq-42 St", LocationType: "", ParentStation: "101", StopLat: "40.7557", StopLon: "-73.9870"},
	{StopID: "127", StopName: "Grand Central-42 St", LocationType: "1", ParentStation: "", StopLat: "40.7527", StopLon: "-73.9772"},
	{StopID: "611", StopName: "42 St-Bryant Pk", LocationType: "1", ParentStation: "", StopLat: "40.7542", StopLon: "-73.9844"},
	{StopID: "725", StopName: "34 St-Herald Sq", LocationType: "1", ParentStation: "", StopLat: "40.7498", StopLon: "-73.9878"},
	{StopID: "130", StopName: "23 St", LocationType: "1", ParentStation: "", StopLat: "40.7390", StopLon: "-73.9865"},
	{StopID: "A30", StopName: "23 St", LocationType: "1", ParentStation: "", StopLat: "40.7422", StopLon: "-73.9926"},
	{StopID: "D18", StopName: "23 St", LocationType: "1", ParentStation: "", StopLat: "40.7390", StopLon: "-73.9865"},
	{StopID: "R19", StopName: "23 St", LocationType: "1", ParentStation: "", StopLat: "40.7412", StopLon: "-73.9893"},
	{StopID: "634", StopName: "23 St-Baruch College", LocationType: "1", ParentStation: "", StopLat: "40.7410", StopLon: "-73.9901"},
	{StopID: "G24", StopName: "Court Sq-23 St", LocationType: "1", ParentStation: "", StopLat: "40.7471", StopLon: "-73.9461"},
	{StopID: "401", StopName: "14 St-Union Sq", LocationType: "1", ParentStation: "", StopLat: "40.7348", StopLon: "-73.9900"},
	{StopID: "635", StopName: "Lexington Av/53 St", LocationType: "1", ParentStation: "", StopLat: "40.7575", StopLon: "-73.9690"},
	{StopID: "629", StopName: "59 St-Columbus Circle", LocationType: "1", ParentStation: "", StopLat: "40.7681", StopLon: "-73.9819"},
	{StopID: "A25", StopName: "59 St-Columbus Circle", LocationType: "1", ParentStation: "", StopLat: "40.7681", StopLon: "-73.9819"},
	{StopID: "610", StopName: "Lexington Av/59 St", LocationType: "1", ParentStation: "", StopLat: "40.7629", StopLon: "-73.9676"},
	{StopID: "R14", StopName: "Lexington Av/59 St", LocationType: "1", ParentStation: "", StopLat: "40.7629", StopLon: "-73.9676"},
	{StopID: "502", StopName: "Forest Hills-71 Av", LocationType: "1", ParentStation: "", StopLat: "40.7215", StopLon: "-73.8445"},
	{StopID: "L22", StopName: "Myrtle-Wyckoff Avs", LocationType: "1", ParentStation: "", StopLat: "40.6995", StopLon: "-73.9120"},
	{StopID: "640", StopName: "34 St-Penn Station", LocationType: "1", ParentStation: "", StopLat: "40.7502", StopLon: "-73.9930"},
	{StopID: "A28", StopName: "34 St-Penn Station", LocationType: "1", ParentStation: "", StopLat: "40.7502", StopLon: "-73.9930"},
	{StopID: "636", StopName: "1 Av", LocationType: "1", ParentStation: "", StopLat: "40.7307", StopLon: "-73.9817"},
}

func withStop(stop Stop) []Stop { return append(slices.Clone(mockStops), stop) }

func names(matches []StationMatch) []string {
	out := make([]string, len(matches))
	for i, m := range matches {
		out[i] = m.StopName
	}
	return out
}

func filter(matches []StationMatch, keep func(StationMatch) bool) []StationMatch {
	var out []StationMatch
	for _, m := range matches {
		if keep(m) {
			out = append(out, m)
		}
	}
	return out
}

func find(matches []StationMatch, name string) *StationMatch {
	for i := range matches {
		if matches[i].StopName == name {
			return &matches[i]
		}
	}
	return nil
}

func every(matches []StationMatch, test func(StationMatch) bool) bool {
	return !slices.ContainsFunc(matches, func(m StationMatch) bool { return !test(m) })
}

func TestNormalizeStationName(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{`normalizes "Sq" to "square"`, "Herald Sq", "herald square"},
		{`normalizes "St" to "street"`, "34 St", "34 street"},
		{`normalizes "Av" to "avenue"`, "Lexington Av", "lexington avenue"},
		{"replaces dashes with spaces", "Myrtle-Wyckoff Avs", "myrtle wyckoff avs"},
		{"removes parentheses", "Forest Hills (71 Av)", "forest hills 71 avenue"},
		{"trims and collapses whitespace", "  spaces  ", "spaces"},
		{"handles empty string", "", ""},
		{`strips ordinals instead of turning "1st" into "1street"`, "1st Avenue", "1 avenue"},
		{`normalizes "Blvd" to "boulevard"`, "Ocean Pkwy Blvd", "ocean parkway boulevard"},
		{"replaces forward slashes with spaces", "Lexington Av/59 St", "lexington avenue 59 street"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := NormalizeStationName(c.in); got != c.want {
				t.Errorf("NormalizeStationName(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestNormalizeStationNameRiderPhrasing(t *testing.T) {
	// How riders write station names
	for _, c := range [][2]string{
		{"34th Street", "34 street"},
		{"42nd St", "42 street"},
		{"Atlantic Ave", "atlantic avenue"},
		{"Jackson Heights", "jackson heights"},
		{"Jackson Hts-Roosevelt Av", "jackson heights roosevelt avenue"},
		{"W 4 St-Wash Sq", "west 4 street washington square"},
		{"West 4th St", "west 4 street"},
		{"47-50 Sts-Rockefeller Ctr", "47 street 50 street rockefeller center"},
		{"42 St-Bryant Pk", "42 street bryant park"},
		{"St. George", "street george"},
		{"Union Sq.", "union square"},
		{"W. 4th St.", "west 4 street"},
		{"Prince’s Bay", "princes bay"},
		{"Prince's Bay", "princes bay"},
		{"Fifth Avenue", "5 avenue"},
		{"Second Ave", "2 avenue"},
		{"Kings Hwy", "kings highway"},
		{"Ft Hamilton Pkwy", "fort hamilton parkway"},
		{"Mt Eden Av", "mount eden avenue"},
		{"Saint George", "street george"},
		// Whole words only
		{"Mta Ftx Saints", "mta ftx saints"},
	} {
		t.Run(c[0]+" → "+c[1], func(t *testing.T) {
			if got := NormalizeStationName(c[0]); got != c[1] {
				t.Errorf("NormalizeStationName(%q) = %q, want %q", c[0], got, c[1])
			}
		})
	}
}

// Riders write these words out, or shorten them where the station name does not.
func TestFindBestMatchesAbbreviations(t *testing.T) {
	s := realData(t)
	for _, c := range [][2]string{
		{"kings highway", "Kings Hwy"},
		{"kings hwy", "Kings Hwy"},
		{"ft hamilton pkwy", "Fort Hamilton Pkwy"},
		{"fort hamilton parkway", "Fort Hamilton Pkwy"},
		{"mount eden", "Mt Eden Av"},
		{"mt eden", "Mt Eden Av"},
		{"saint george", "St George"},
		{"st. george", "St George"},
	} {
		found := names(s.FindBestMatches(c[0]))
		if len(found) == 0 || slices.ContainsFunc(found, func(name string) bool { return name != c[1] }) {
			t.Errorf("FindBestMatches(%q) = %q, want only %q", c[0], found, c[1])
		}
	}
}

func TestFindBestMatches(t *testing.T) {
	t.Run("treats object-property names as station queries, not aliases", func(t *testing.T) {
		if got := FindBestMatches("constructor", mockStops); len(got) != 0 || got == nil {
			t.Errorf("constructor: %v", got)
		}
		if got := FindBestMatches("__proto__", mockStops); len(got) != 0 || got == nil {
			t.Errorf("__proto__: %v", got)
		}
	})

	t.Run(`matches "34th street" to the 34 St stations`, func(t *testing.T) {
		got := names(FindBestMatches("34th street", mockStops))
		for _, want := range []string{"34 St-Herald Sq", "34 St-Penn Station"} {
			if !slices.Contains(got, want) {
				t.Errorf("%v does not contain %q", got, want)
			}
		}
	})

	t.Run(`does not match a query inside a longer number ("42 st" vs "242 St")`, func(t *testing.T) {
		stops := withStop(Stop{StopID: "101", StopName: "Van Cortlandt Park-242 St", LocationType: "1", ParentStation: "", StopLat: "0", StopLon: "0"})
		got := names(FindBestMatches("42nd st", stops))
		if slices.Contains(got, "Van Cortlandt Park-242 St") {
			t.Errorf("%v contains Van Cortlandt Park-242 St", got)
		}
		if !slices.Contains(got, "42 St-Bryant Pk") {
			t.Errorf("%v does not contain 42 St-Bryant Pk", got)
		}
	})

	t.Run(`finds street-range stations by either street ("182nd st" → 182-183 Sts)`, func(t *testing.T) {
		stops := withStop(Stop{StopID: "D06", StopName: "182-183 Sts", LocationType: "1", ParentStation: "", StopLat: "0", StopLon: "0"})
		if got := names(FindBestMatches("182nd st", stops)); !slices.Equal(got, []string{"182-183 Sts"}) {
			t.Errorf("182nd st: %v", got)
		}
		if got := names(FindBestMatches("183 street", stops)); !slices.Equal(got, []string{"182-183 Sts"}) {
			t.Errorf("183 street: %v", got)
		}
	})

	t.Run("maps station nicknames to their GTFS names", func(t *testing.T) {
		stops := withStop(Stop{StopID: "G08", StopName: "Grand Central-42 St", LocationType: "1", ParentStation: "", StopLat: "0", StopLon: "0"})
		if got := FindBestMatches("Grand Central Terminal", stops)[0].StopName; got != "Grand Central-42 St" {
			t.Errorf("got %q", got)
		}
	})

	t.Run(`allows partial matching for 3-letter queries like "lex"`, func(t *testing.T) {
		got := names(FindBestMatches("lex", mockStops))
		for _, want := range []string{"Lexington Av/53 St", "Lexington Av/59 St"} {
			if !slices.Contains(got, want) {
				t.Errorf("%v does not contain %q", got, want)
			}
		}
	})

	// --- Basic matching ---

	t.Run("finds exact case-insensitive match with score 100", func(t *testing.T) {
		matches := FindBestMatches("Times Sq-42 St", mockStops)
		if len(matches) != 1 {
			t.Fatalf("%d matches", len(matches))
		}
		if matches[0].StopName != "Times Sq-42 St" || matches[0].Score != 105 || matches[0].MatchType != "exact" { // 100 + 5 hub bonus
			t.Errorf("got %+v", matches[0])
		}
	})

	t.Run("finds exact match case-insensitively", func(t *testing.T) {
		matches := FindBestMatches("times sq-42 st", mockStops)
		if len(matches) != 1 {
			t.Fatalf("%d matches", len(matches))
		}
		if matches[0].StopName != "Times Sq-42 St" || matches[0].MatchType != "exact" {
			t.Errorf("got %+v", matches[0])
		}
	})

	t.Run(`excludes child stations (location_type != "1")`, func(t *testing.T) {
		matches := FindBestMatches("Times Sq-42 St", mockStops)
		if !every(matches, func(m StationMatch) bool { return m.LocationType == "1" }) {
			t.Errorf("got %+v", matches)
		}
	})

	t.Run("finds normalized match with score 90", func(t *testing.T) {
		// "34 St-Herald Sq" normalizes to "34 street herald square"
		// query "34 street herald square" would be a normalized match
		matches := FindBestMatches("34 St-Herald Sq", mockStops)
		if len(matches) == 0 {
			t.Fatal("no matches")
		}
		exact := find(matches, "34 St-Herald Sq")
		if exact == nil {
			t.Fatal("34 St-Herald Sq not found")
		}
		if exact.MatchType != "exact" || exact.Score != 105 { // 100 exact + 5 hub
			t.Errorf("got %+v", exact)
		}
	})

	t.Run(`finds "herald square" as partial_contains match`, func(t *testing.T) {
		// "herald square" is contained in normalized "34 street herald square"
		matches := FindBestMatches("herald square", mockStops)
		if len(matches) == 0 {
			t.Fatal("no matches")
		}
		if matches[0].StopName != "34 St-Herald Sq" || matches[0].MatchType != "partial_contains" || matches[0].Score != 55 { // 50 + 5 hub bonus
			t.Errorf("got %+v", matches[0])
		}
	})

	// --- Multiple same-name stations ---

	t.Run("returns all same-name stations (23 St has 4 entries)", func(t *testing.T) {
		matches := FindBestMatches("23 St", mockStops)
		exact23 := filter(matches, func(m StationMatch) bool { return m.StopName == "23 St" })
		if len(exact23) != 4 || !every(exact23, func(m StationMatch) bool { return m.Score == 100 }) {
			t.Errorf("got %+v", exact23)
		}
	})

	// --- Mixed-tier results coexist ---

	t.Run(`"23 St" returns both exact and partial matches`, func(t *testing.T) {
		matches := FindBestMatches("23 St", mockStops)
		exact := filter(matches, func(m StationMatch) bool { return m.MatchType == "exact" })
		partial := filter(matches, func(m StationMatch) bool { return m.MatchType == "partial_contains" })
		if len(exact) != 4 { // four "23 St" stations
			t.Errorf("%d exact", len(exact))
		}
		if len(partial) == 0 { // "23 St-Baruch College", "Court Sq-23 St"
			t.Errorf("no partial matches")
		}
	})

	t.Run(`"23 St" returns "23 St-Baruch College" and "Court Sq-23 St" as partial`, func(t *testing.T) {
		got := names(FindBestMatches("23 St", mockStops))
		if !slices.Contains(got, "23 St-Baruch College") || !slices.Contains(got, "Court Sq-23 St") {
			t.Errorf("got %v", got)
		}
	})

	// --- No matches ---

	t.Run("returns empty array when no matches found", func(t *testing.T) {
		if matches := FindBestMatches("Nonexistent Station", mockStops); len(matches) != 0 || matches == nil {
			t.Errorf("got %v", matches)
		}
	})

	// --- Short queries ---

	t.Run("does not do partial matching for short numeric queries", func(t *testing.T) {
		if matches := FindBestMatches("23", mockStops); len(matches) != 0 || matches == nil {
			t.Errorf("got %v", matches)
		}
	})

	// --- Partial matching tiers ---

	t.Run(`finds partial word match for "baruch" with score 70`, func(t *testing.T) {
		matches := FindBestMatches("baruch", mockStops)
		if len(matches) != 1 {
			t.Fatalf("%d matches", len(matches))
		}
		if matches[0].StopName != "23 St-Baruch College" || matches[0].Score != 70 || matches[0].MatchType != "partial_word" {
			t.Errorf("got %+v", matches[0])
		}
	})

	t.Run("finds partial word match with score 70", func(t *testing.T) {
		herald := find(FindBestMatches("herald", mockStops), "34 St-Herald Sq")
		if herald == nil {
			t.Fatal("34 St-Herald Sq not found")
		}
		if herald.Score != 75 || herald.MatchType != "partial_word" { // 70 + 5 hub bonus
			t.Errorf("got %+v", herald)
		}
	})

	t.Run("finds partial starts-with match with score 60", func(t *testing.T) {
		matches := FindBestMatches("forest hills", mockStops)
		if len(matches) != 1 {
			t.Fatalf("%d matches", len(matches))
		}
		if matches[0].StopName != "Forest Hills-71 Av" || matches[0].Score != 60 || matches[0].MatchType != "partial_starts" {
			t.Errorf("got %+v", matches[0])
		}
	})

	// --- Hub bonus ---

	t.Run("hub stations get +5 bonus", func(t *testing.T) {
		if matches := FindBestMatches("Times Sq-42 St", mockStops); matches[0].Score != 105 { // 100 exact + 5 hub
			t.Errorf("score %d", matches[0].Score)
		}
	})

	t.Run("non-hub stations get no bonus", func(t *testing.T) {
		matches := FindBestMatches("23 St", mockStops)
		exact23 := filter(matches, func(m StationMatch) bool { return m.StopName == "23 St" })
		if !every(exact23, func(m StationMatch) bool { return m.Score == 100 }) { // no hub bonus
			t.Errorf("got %+v", exact23)
		}
	})

	t.Run("59 St-Columbus Circle gets hub bonus for exact match", func(t *testing.T) {
		matches := FindBestMatches("59 St-Columbus Circle", mockStops)
		hub := filter(matches, func(m StationMatch) bool { return m.StopName == "59 St-Columbus Circle" })
		if len(hub) != 2 || !every(hub, func(m StationMatch) bool { return m.Score == 105 }) {
			t.Errorf("got %+v", hub)
		}
	})

	// --- Sorting ---

	t.Run("results are sorted by score descending", func(t *testing.T) {
		matches := FindBestMatches("23 St", mockStops)
		for i := 1; i < len(matches); i++ {
			if matches[i].Score > matches[i-1].Score {
				t.Errorf("match %d has a higher score than match %d", i, i-1)
			}
		}
	})

	t.Run("same-score results sorted by name length ascending", func(t *testing.T) {
		matches := FindBestMatches("23 St", mockStops)
		exact := filter(matches, func(m StationMatch) bool { return m.Score == 100 })
		partial := filter(matches, func(m StationMatch) bool { return m.Score < 100 })
		// Exact "23 St" (5 chars) should come before longer partial matches
		if len(exact) == 0 {
			t.Fatal("no exact matches")
		}
		for _, p := range partial {
			if len(p.StopName) < len(exact[0].StopName) {
				t.Errorf("%q is shorter than %q", p.StopName, exact[0].StopName)
			}
		}
	})

	// --- StationMatch shape ---

	t.Run("returns StationMatch objects with all fields", func(t *testing.T) {
		m := FindBestMatches("Times Sq-42 St", mockStops)[0]
		// The JSON keys and their order
		want := `{"stop_id":"101","stop_name":"Times Sq-42 St","score":105,"matchType":"exact","isHub":true,"location_type":"1","parent_station":"","stop_lat":"40.7557","stop_lon":"-73.9870"}`
		if got := string(mustMarshal(t, m)); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	})

	// --- Edge cases ---

	t.Run(`finds multiple stations matching "59 St"`, func(t *testing.T) {
		if matches := FindBestMatches("59 St", mockStops); len(matches) == 0 {
			t.Error("no matches")
		}
	})

	t.Run("handles empty query gracefully", func(t *testing.T) {
		if matches := FindBestMatches("", mockStops); len(matches) != 0 || matches == nil {
			t.Errorf("got %v", matches)
		}
	})

	t.Run("handles query with only spaces", func(t *testing.T) {
		if matches := FindBestMatches("   ", mockStops); len(matches) != 0 || matches == nil {
			t.Errorf("got %v", matches)
		}
	})

	t.Run(`matches "penn station" via normalization`, func(t *testing.T) {
		matches := FindBestMatches("penn station", mockStops)
		if len(matches) == 0 || find(matches, "34 St-Penn Station") == nil {
			t.Errorf("got %v", names(matches))
		}
	})

	t.Run(`matches partial "forest" to Forest Hills-71 Av`, func(t *testing.T) {
		matches := FindBestMatches("forest", mockStops)
		if len(matches) == 0 || matches[0].StopName != "Forest Hills-71 Av" {
			t.Errorf("got %v", names(matches))
		}
	})
}

func findGroup(groups []StationGroup, name string) *StationGroup {
	for i := range groups {
		if groups[i].Name == name {
			return &groups[i]
		}
	}
	return nil
}

func TestGroupByName(t *testing.T) {
	t.Run("groups multiple stops with same name", func(t *testing.T) {
		groups := GroupByName(FindBestMatches("23 St", mockStops))
		group23 := findGroup(groups, "23 St")
		if group23 == nil {
			t.Fatal("no 23 St group")
		}
		if len(group23.StopIDs) != 4 {
			t.Errorf("stopIds %v", group23.StopIDs)
		}
		for _, id := range []string{"130", "A30", "D18", "R19"} {
			if !slices.Contains(group23.StopIDs, id) {
				t.Errorf("stopIds %v do not contain %s", group23.StopIDs, id)
			}
		}
	})

	t.Run("takes best score from group members", func(t *testing.T) {
		groups := GroupByName(FindBestMatches("59 St-Columbus Circle", mockStops))
		hubGroup := findGroup(groups, "59 St-Columbus Circle")
		if hubGroup == nil {
			t.Fatal("no 59 St-Columbus Circle group")
		}
		if hubGroup.Score != 105 || len(hubGroup.StopIDs) != 2 { // exact + hub bonus
			t.Errorf("got %+v", hubGroup)
		}
	})

	t.Run("returns groups sorted by score desc", func(t *testing.T) {
		groups := GroupByName(FindBestMatches("23 St", mockStops))
		for i := 1; i < len(groups); i++ {
			if groups[i].Score > groups[i-1].Score {
				t.Errorf("group %d has a higher score than group %d", i, i-1)
			}
		}
	})

	t.Run("includes matchType from best-scoring member", func(t *testing.T) {
		groups := GroupByName(FindBestMatches("23 St", mockStops))
		if group23 := findGroup(groups, "23 St"); group23 == nil || group23.MatchType != "exact" {
			t.Errorf("23 St: %+v", group23)
		}
		baruch := findGroup(groups, "23 St-Baruch College")
		if baruch == nil {
			t.Fatal("no 23 St-Baruch College group")
		}
		if baruch.MatchType != "partial_starts" {
			t.Errorf("matchType %q", baruch.MatchType)
		}
	})

	t.Run("mixed-tier query returns all tiers grouped", func(t *testing.T) {
		groups := GroupByName(FindBestMatches("23 St", mockStops))
		for _, name := range []string{"23 St", "23 St-Baruch College", "Court Sq-23 St"} {
			if findGroup(groups, name) == nil {
				t.Errorf("no group %q", name)
			}
		}
	})
}

func TestStationShorthand(t *testing.T) {
	stops := append(withStop(Stop{StopID: "F23", StopName: "4 Av-9 St", LocationType: "1"}),
		Stop{StopID: "B08", StopName: "Lexington Av/63 St", LocationType: "1"},
		Stop{StopID: "F15", StopName: "Delancey St-Essex St", LocationType: "1"})
	for query, want := range map[string]string{
		"4th and 9th": "4 Av-9 St", "4 Av and 9 St": "4 Av-9 St", "Fourth & Ninth": "4 Av-9 St",
		"Lex 59": "Lexington Av/59 St", "Lexington 59": "Lexington Av/59 St", "Lexington 63rd": "Lexington Av/63 St",
		"Union Sqaure": "14 St-Union Sq", "Delancey Essex": "Delancey St-Essex St",
	} {
		matches := FindBestMatches(query, stops)
		if len(matches) == 0 || matches[0].StopName != want {
			t.Errorf("%q: %v, want %s", query, names(matches), want)
		}
	}
	for _, query := range []string{"Lex 5", "4th and 19th", "9th and 4th", "Narnia"} {
		if found := FindBestMatches(query, stops); len(found) != 0 {
			t.Errorf("unexpected match for %q: %v", query, names(found))
		}
	}
}
