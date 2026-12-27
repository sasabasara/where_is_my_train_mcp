package stations

// Golden tests. testdata/golden/*.json.gz (gzipped JSON; csv.json is plain) was
// recorded from the previous TypeScript implementation of this server, over the
// inputs below on the same MTA files (testdata/gtfs, testdata/stations), with
// scripts that are no longer in the repository; both are in git history at commit
// c9a6b19. Every input is replayed here and the result must be identical. After an
// intended change of name matching, updateGolden brings matching.json and
// normalize.json up to date.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"unicode"
	"unicode/utf8"

	"whereismytrain/internal/compat"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// matchRow is how the golden files write a StationMatch: [stop_id, score, matchType, isHub].
func matchRows(matches []StationMatch) [][]any {
	rows := make([][]any, len(matches))
	for i, m := range matches {
		rows[i] = []any{m.StopID, float64(m.Score), m.MatchType, m.IsHub}
	}
	return rows
}

// groupRows is how the golden files write a StationGroup: [name, stopIds, score, matchType].
func groupRows(groups []StationGroup) [][]any {
	rows := make([][]any, len(groups))
	for i, g := range groups {
		ids := make([]any, len(g.StopIDs))
		for j, id := range g.StopIDs {
			ids[j] = id
		}
		rows[i] = []any{g.Name, ids, float64(g.Score), g.MatchType}
	}
	return rows
}

func sameRows(got [][]any, want [][]any) bool {
	if len(got) == 0 && len(want) == 0 {
		return true
	}
	return reflect.DeepEqual(got, want)
}

func TestGoldenMatching(t *testing.T) {
	s := realData(t)
	var golden struct {
		Queries [][]json.RawMessage `json:"queries"`
	}
	if updateGolden {
		updateGoldenFile(t, "matching.json", &golden, func() (changed int) {
			for _, c := range golden.Queries {
				query, before := decode[string](t, c[0]), changed
				if got := NormalizeStationName(query); got != decode[string](t, c[1]) {
					c[1] = mustMarshal(t, got)
					changed = before + 1
				}
				matches := s.FindBestMatches(query)
				for i, got := range [][][]any{matchRows(matches), groupRows(s.GroupByComplex(matches)), groupRows(GroupByName(matches))} {
					if !sameRows(got, decode[[][]any](t, c[2+i])) {
						c[2+i] = mustMarshal(t, got)
						changed = before + 1
					}
				}
			}
			return changed
		})
	}
	goldenFile(t, "matching.json", &golden)
	if len(golden.Queries) < 2500 {
		t.Fatalf("only %d queries in the golden file", len(golden.Queries))
	}

	stopByID := map[string]Stop{}
	for _, stop := range s.GetStopsData() {
		stopByID[stop.StopID] = stop
	}

	f := &failures{t: t}
	var withMatches atomic.Int64
	eachParallel(len(golden.Queries), func(i int) {
		c := golden.Queries[i]
		query := decode[string](t, c[0])
		if got, want := NormalizeStationName(query), decode[string](t, c[1]); got != want {
			f.add("NormalizeStationName(%q) = %q, want %q", query, got, want)
		}

		matches := s.FindBestMatches(query)
		wantMatches := decode[[][]any](t, c[2])
		if !sameRows(matchRows(matches), wantMatches) {
			f.add("FindBestMatches(%q) =\n  %v, want\n  %v", query, matchRows(matches), wantMatches)
		}
		if len(wantMatches) > 0 {
			withMatches.Add(1)
		}
		// The remaining fields are those of the stops.txt row (the generator checked the same)
		for _, m := range matches {
			row := stopByID[m.StopID]
			if m.StopName != row.StopName || m.LocationType != "1" || m.ParentStation != row.ParentStation ||
				m.StopLat != row.StopLat || m.StopLon != row.StopLon {
				f.add("FindBestMatches(%q): match %+v differs from its stop row %+v", query, m, row)
			}
		}
		// The package function, which normalizes the stop names on every call, agrees
		// with the precomputed index (checked on every 50th query: it is slow)
		if i%50 == 0 {
			if again := FindBestMatches(query, s.GetStopsData()); !reflect.DeepEqual(again, matches) {
				f.add("FindBestMatches(%q, stops) differs from Service.FindBestMatches", query)
			}
		}

		if got, want := groupRows(s.GroupByComplex(matches)), decode[[][]any](t, c[3]); !sameRows(got, want) {
			f.add("GroupByComplex(%q) =\n  %v, want\n  %v", query, got, want)
		}
		if got, want := groupRows(GroupByName(matches)), decode[[][]any](t, c[4]); !sameRows(got, want) {
			f.add("GroupByName(%q) =\n  %v, want\n  %v", query, got, want)
		}
	})
	f.done()
	if withMatches.Load() < 1500 {
		t.Errorf("only %d queries with matches", withMatches.Load())
	}
	t.Logf("%d queries (%d with matches), %d comparisons", len(golden.Queries), withMatches.Load(), 4*len(golden.Queries))
}

func TestGoldenNormalize(t *testing.T) {
	s := realData(t)
	var golden struct {
		Cases    [][]string          `json:"cases"`
		NoGroups [][]json.RawMessage `json:"groupByComplexWithoutStationList"`
	}
	// No stop has a complex: each stop is its own group
	none := func(string) (string, bool) { return "", false }
	if updateGolden {
		updateGoldenFile(t, "normalize.json", &golden, func() (changed int) {
			for _, c := range golden.Cases {
				if got := NormalizeStationName(c[0]); got != c[1] {
					c[1] = got
					changed++
				}
			}
			for _, c := range golden.NoGroups {
				got := groupRows(GroupByComplex(s.FindBestMatches(decode[string](t, c[0])), none))
				if !sameRows(got, decode[[][]any](t, c[1])) {
					c[1] = mustMarshal(t, got)
					changed++
				}
			}
			return changed
		})
	}
	goldenFile(t, "normalize.json", &golden)
	f := &failures{t: t}
	for _, c := range golden.Cases {
		if got := NormalizeStationName(c[0]); got != c[1] {
			f.add("NormalizeStationName(%q) = %q, want %q", c[0], got, c[1])
		}
	}
	for _, c := range golden.NoGroups {
		query := decode[string](t, c[0])
		got := groupRows(GroupByComplex(s.FindBestMatches(query), none))
		if want := decode[[][]any](t, c[1]); !sameRows(got, want) {
			f.add("GroupByComplex(%q, none) =\n  %v, want\n  %v", query, got, want)
		}
	}
	f.done()
	if len(golden.Cases) < 3000 || len(golden.NoGroups) < 200 {
		t.Errorf("golden coverage too small: %d, %d", len(golden.Cases), len(golden.NoGroups))
	}
	t.Logf("%d normalizeStationName + %d groupByComplex comparisons", len(golden.Cases), len(golden.NoGroups))
}

func TestGoldenStops(t *testing.T) {
	s := realData(t)
	var golden struct {
		Counts       map[string]int             `json:"counts"`
		SHA256       map[string]string          `json:"sha256"`
		StationInfos map[string]json.RawMessage `json:"stationInfos"`
		Stops        [][]json.RawMessage        `json:"stops"`
	}
	goldenFile(t, "stops.json", &golden)

	if got := len(s.GetStopsData()); got != golden.Counts["stops"] {
		t.Errorf("%d stops, want %d", got, golden.Counts["stops"])
	}
	if got := len(s.GetTransfersData()); got != golden.Counts["transfers"] {
		t.Errorf("%d transfers, want %d", got, golden.Counts["transfers"])
	}
	if got := len(s.GetRoutesData()); got != golden.Counts["routes"] {
		t.Errorf("%d routes, want %d", got, golden.Counts["routes"])
	}
	// Stop has every column of stops.txt in file order, so its JSON is that of the recorded rows
	if got := sha256Hex(compat.MustMarshal(s.GetStopsData())); got != golden.SHA256["stops"] {
		t.Errorf("stops differ from the reference server's rows (sha256 %s, want %s)", got, golden.SHA256["stops"])
	}

	f := &failures{t: t}
	// The whole object, as JSON
	if len(golden.StationInfos) != 496 {
		t.Errorf("%d station infos in the golden file", len(golden.StationInfos))
	}
	for id, want := range golden.StationInfos {
		info := s.GetStationInfo(id)
		got := "null"
		if info != nil {
			got = string(compat.MustMarshal(info))
		}
		if got != string(want) {
			f.add("GetStationInfo(%q) = %s, want %s", id, got, want)
		}
	}

	known := 0
	for _, c := range golden.Stops {
		id := decode[string](t, c[0])
		if got, want := s.GetStopName(id), decode[string](t, c[1]); got != want {
			f.add("GetStopName(%q) = %q, want %q", id, got, want)
		}
		wantKnown := decode[bool](t, c[2])
		if got := s.IsKnownStop(id); got != wantKnown {
			f.add("IsKnownStop(%q) = %v, want %v", id, got, wantKnown)
		}
		if wantKnown {
			known++
		}

		wantInfo := decode[*string](t, c[3]) // the stopId of the station found, or null
		info := s.GetStationInfo(id)
		if (info == nil) != (wantInfo == nil) || (info != nil && info.StopID != *wantInfo) {
			f.add("GetStationInfo(%q) = %+v, want station %v", id, info, c[3])
		}

		complex := []string{}
		for _, station := range s.GetComplexStations(id) {
			complex = append(complex, station.StopID)
		}
		if want := decode[[]string](t, c[4]); !slices.Equal(complex, want) {
			f.add("GetComplexStations(%q) = %v, want %v", id, complex, want)
		}
		if got, want := s.GetComplexRoutes(id), decode[[]string](t, c[5]); !slices.Equal(got, want) || got == nil {
			f.add("GetComplexRoutes(%q) = %v, want %v", id, got, want)
		}

		wantLabel := decode[*string](t, c[6])
		label, ok := s.DirectionLabel(id)
		if ok != (wantLabel != nil) || (ok && label != *wantLabel) || (!ok && label != "") {
			f.add("DirectionLabel(%q) = %q, %v; want %s", id, label, ok, c[6])
		}

		wantComplex := decode[*string](t, c[7])
		complexID, ok := s.ComplexOf(id)
		if ok != (wantComplex != nil) || (ok && complexID != *wantComplex) {
			f.add("ComplexOf(%q) = %q, %v; want %s", id, complexID, ok, c[7])
		}
	}
	f.done()
	if known < 1488 || len(golden.Stops) < 1500 {
		t.Errorf("golden coverage: %d stop IDs, %d known", len(golden.Stops), known)
	}
	t.Logf("%d stop IDs x 7 lookups, %d station infos", len(golden.Stops), len(golden.StationInfos))
}

func TestGoldenDirections(t *testing.T) {
	s := realData(t)
	var golden struct {
		Platforms  []string            `json:"platforms"`
		Directions [][]json.RawMessage `json:"directions"`
	}
	goldenFile(t, "directions.json", &golden)
	f := &failures{t: t}
	var matches atomic.Int64
	eachParallel(len(golden.Directions), func(i int) {
		c := golden.Directions[i]
		requested := decode[string](t, c[0])
		if got, want := NormalizeDirection(requested), decode[string](t, c[1]); got != want {
			f.add("NormalizeDirection(%q) = %q, want %q", requested, got, want)
		}
		wantCompass := ""
		if compass := decode[*string](t, c[2]); compass != nil {
			wantCompass = *compass
		}
		if got := CompassDirection(requested); got != wantCompass {
			f.add("CompassDirection(%q) = %q, want %q", requested, got, wantCompass)
		}
		want := decode[string](t, c[3])
		if len(want) != len(golden.Platforms) {
			f.add("golden row for %q has %d platforms", requested, len(want))
			return
		}
		for j, platform := range golden.Platforms {
			got := s.DirectionMatches(platform, requested)
			if got != (want[j] == '1') {
				f.add("DirectionMatches(%q, %q) = %v, want %v", platform, requested, got, !got)
			}
			if got {
				matches.Add(1)
			}
		}
	})
	f.done()
	if len(golden.Directions) < 300 || len(golden.Platforms) < 100 || matches.Load() < 5000 {
		t.Errorf("golden coverage: %d directions, %d platforms, %d matches", len(golden.Directions), len(golden.Platforms), matches.Load())
	}
	t.Logf("%d directions x %d platforms (%d matching)", len(golden.Directions), len(golden.Platforms), matches.Load())
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func allASCII(list []string) bool {
	return !slices.ContainsFunc(list, func(s string) bool { return !isASCII(s) })
}

func TestGoldenLines(t *testing.T) {
	s := realData(t)
	var golden struct {
		IDs               []string            `json:"ids"`
		RiderLine         [][]json.RawMessage `json:"riderLine"`
		RouteMatchesLine  []string            `json:"routeMatchesLine"`
		RouteUndefined    string              `json:"routeMatchesLineUndefined"`
		StationIDs        []string            `json:"stationIds"`
		StationServesLine []string            `json:"stationServesLine"`
		SortRoutes        [][][]string        `json:"sortRoutes"`
		RiderLines        [][][]string        `json:"riderLines"`
	}
	goldenFile(t, "lines.json", &golden)
	f := &failures{t: t}

	// Every route_id of routes.txt is among the inputs
	for _, route := range s.GetRoutesData() {
		if !slices.Contains(golden.IDs, route.RouteID) {
			t.Errorf("route %q of routes.txt is not in the golden inputs", route.RouteID)
		}
	}

	for i, id := range golden.IDs {
		line, express := RiderLine(id)
		if wantLine, wantExpress := decode[string](t, golden.RiderLine[i][0]), decode[bool](t, golden.RiderLine[i][1]); line != wantLine || express != wantExpress {
			f.add("RiderLine(%q) = %q, %v; want %q, %v", id, line, express, wantLine, wantExpress)
		}
		for j, line := range golden.IDs {
			// An empty route ID stands for a missing one too: neither matches anything
			if got, want := RouteMatchesLine(id, line), golden.RouteMatchesLine[i][j] == '1'; got != want {
				f.add("RouteMatchesLine(%q, %q) = %v, want %v", id, line, got, want)
			}
		}
		if got, want := RouteMatchesLine("", id), golden.RouteUndefined[i] == '1'; got != want {
			f.add("RouteMatchesLine(undefined, %q) = %v, want %v", id, got, want)
		}
	}

	if len(golden.StationIDs) != 496 {
		t.Errorf("%d stations in the golden file", len(golden.StationIDs))
	}
	for i, stationID := range golden.StationIDs {
		info := s.GetStationInfo(stationID)
		if info == nil {
			t.Fatalf("station %q is not loaded", stationID)
		}
		for j, line := range golden.IDs {
			want := golden.StationServesLine[i][j] == '1'
			if got := StationServesLine(info, line); got != want {
				f.add("StationServesLine(%q, %q) = %v, want %v", stationID, line, got, want)
			}
			if got := s.StationServesLine(info, line); got != want {
				f.add("Service.StationServesLine(%q, %q) = %v, want %v", stationID, line, got, want)
			}
		}
	}

	// SortRoutes and RiderLines are exact for ASCII; lists with other characters
	// are compared too, but their order is documented as not exact (collate.go)
	exact, inexact, inexactSame := 0, 0, 0
	check := func(name string, cases [][][]string, fn func([]string) []string) {
		for _, c := range cases {
			input, want := c[0], c[1]
			before := slices.Clone(input)
			got := fn(input)
			if !slices.Equal(input, before) {
				f.add("%s(%q) changed its argument", name, before)
			}
			if got == nil {
				f.add("%s(%q) returned nil", name, input)
			}
			same := slices.Equal(got, want)
			if allASCII(input) {
				exact++
				if !same {
					f.add("%s(%q) = %q, want %q", name, input, got, want)
				}
			} else {
				inexact++
				if same {
					inexactSame++
				}
			}
		}
	}
	check("SortRoutes", golden.SortRoutes, SortRoutes)
	check("RiderLines", golden.RiderLines, RiderLines)
	f.done()

	if len(golden.IDs) < 100 || exact < 1400 {
		t.Errorf("golden coverage: %d ids, %d ASCII lists", len(golden.IDs), exact)
	}
	t.Logf("%d ids: %d riderLine, %d routeMatchesLine, %d stationServesLine; sortRoutes/riderLines: %d ASCII lists exact, %d of %d lists with non-ASCII strings also equal",
		len(golden.IDs), len(golden.IDs), len(golden.IDs)*(len(golden.IDs)+1), len(golden.StationIDs)*len(golden.IDs), exact, inexactSame, inexact)
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

func TestGoldenCollate(t *testing.T) {
	var golden struct {
		Pairs [][]json.RawMessage `json:"pairs"`
	}
	goldenFile(t, "collate.json", &golden)
	f := &failures{t: t}
	counts := map[int]int{}
	for _, p := range golden.Pairs {
		a, b, want := decode[string](t, p[0]), decode[string](t, p[1]), decode[int](t, p[2])
		if !isASCII(a) || !isASCII(b) {
			t.Fatalf("golden pair %q, %q is not ASCII", a, b)
		}
		if got := sign(localeCompareEnNumeric(a, b)); got != want {
			f.add("localeCompare(%q, %q) = %d, want %d", a, b, got, want)
		}
		// and the other way round
		if got := sign(localeCompareEnNumeric(b, a)); got != -want {
			f.add("localeCompare(%q, %q) = %d, want %d", b, a, got, -want)
		}
		counts[want]++
	}
	f.done()
	if len(golden.Pairs) < 50000 || counts[0] < 1000 || counts[-1] < 10000 || counts[1] < 10000 {
		t.Errorf("golden coverage: %d pairs, %v", len(golden.Pairs), counts)
	}
	t.Logf("%d pairs, both ways (%d less, %d equal, %d greater)", len(golden.Pairs), counts[-1], counts[0], counts[1])
}

// goldenNumber reads a number written as a JSON number, or as text for NaN and ±Infinity.
func goldenNumber(t *testing.T, raw json.RawMessage) float64 {
	t.Helper()
	text := string(raw)
	if strings.HasPrefix(text, `"`) {
		text = decode[string](t, raw)
	}
	x, err := strconv.ParseFloat(text, 64)
	if err != nil {
		t.Fatalf("golden number %s: %v", raw, err)
	}
	return x
}

// ulps is the distance between two floats in units in the last place.
func ulps(a, b float64) float64 {
	if a == b {
		return 0
	}
	ia, ib := int64(math.Float64bits(a)), int64(math.Float64bits(b))
	return math.Abs(float64(ia - ib))
}

func TestGoldenDistance(t *testing.T) {
	var golden struct {
		Distances [][]json.RawMessage `json:"distances"`
	}
	goldenFile(t, "distance.json", &golden)
	f := &failures{t: t}
	identical, maxUlps, maxMetres, finite := 0, 0.0, 0.0, 0
	for _, c := range golden.Distances {
		lat1, lon1, lat2, lon2 := goldenNumber(t, c[0]), goldenNumber(t, c[1]), goldenNumber(t, c[2]), goldenNumber(t, c[3])
		want := goldenNumber(t, c[4])
		got := CalculateDistance(lat1, lon1, lat2, lon2)
		if math.IsNaN(want) || math.IsInf(want, 0) {
			if !(math.IsNaN(want) && math.IsNaN(got)) && got != want {
				f.add("CalculateDistance(%v, %v, %v, %v) = %v, want %v", lat1, lon1, lat2, lon2, got, want)
			}
			continue
		}
		finite++
		if math.Float64bits(got) == math.Float64bits(want) {
			identical++
		}
		maxUlps = math.Max(maxUlps, ulps(got, want))
		maxMetres = math.Max(maxMetres, math.Abs(got-want))
		// What the server shows: the distance rounded to a metre
		if compat.Round(got) != compat.Round(want) {
			f.add("Round(CalculateDistance(%v, %v, %v, %v)) = %v, want %v", lat1, lon1, lat2, lon2, compat.Round(got), compat.Round(want))
		}
		// The raw value may differ in the last bits only (sin/cos/atan2 are not
		// specified to the last bit; see CalculateDistance)
		if math.Abs(got-want) > 1e-6 {
			f.add("CalculateDistance(%v, %v, %v, %v) = %v, want %v", lat1, lon1, lat2, lon2, got, want)
		}
	}
	f.done()
	if len(golden.Distances) < 5000 {
		t.Errorf("only %d distances in the golden file", len(golden.Distances))
	}
	t.Logf("%d distances: all equal after rounding; %d of %d finite values bit-identical, largest difference %.0f ulp = %.3g m",
		len(golden.Distances), identical, finite, maxUlps, maxMetres)
}

// csvRowsJSON is the rows of a CSV text as a JSON list of objects, keys in header order.
func csvRowsJSON(content string) []byte {
	table := parseCSVTable(content)
	rows := make([]*compat.Object, len(table.rows))
	for i, values := range table.rows {
		row := compat.NewObject()
		for index, header := range table.headers {
			if header != "__proto__" {
				row.Set(header, valueAt(values, index))
			}
		}
		rows[i] = row
	}
	return compat.MustMarshal(rows)
}

func TestGoldenCSV(t *testing.T) {
	var golden struct {
		Cases     [][]json.RawMessage `json:"cases"`
		RealFiles []struct {
			File   string            `json:"file"`
			Rows   int               `json:"rows"`
			SHA256 string            `json:"sha256"`
			First  map[string]string `json:"first"`
			Last   map[string]string `json:"last"`
		} `json:"realFiles"`
		CRLF []struct {
			File   string `json:"file"`
			SHA256 string `json:"sha256"`
		} `json:"crlf"`
	}
	goldenFile(t, "csv.json", &golden)

	for _, c := range golden.Cases {
		content := decode[string](t, c[0])
		want := decode[[]map[string]string](t, c[1])
		got := ParseCSV(content)
		if got == nil || len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
			t.Errorf("ParseCSV(%q) =\n  %v, want\n  %v", content, got, want)
		}
		// Key order too: the JSON text is the recorded one
		if gotJSON := string(csvRowsJSON(content)); gotJSON != string(c[1]) {
			t.Errorf("rows of %q as JSON =\n  %s, want\n  %s", content, gotJSON, c[1])
		}
	}

	for _, file := range golden.RealFiles {
		content := string(mustRead(t, "testdata/gtfs/"+file.File))
		rows := ParseCSV(content)
		if len(rows) != file.Rows {
			t.Errorf("%s: %d rows, want %d", file.File, len(rows), file.Rows)
			continue
		}
		if got := sha256Hex(csvRowsJSON(content)); got != file.SHA256 {
			t.Errorf("%s: rows differ from the reference server's (sha256 %s, want %s)", file.File, got, file.SHA256)
		}
		if !reflect.DeepEqual(rows[0], file.First) || !reflect.DeepEqual(rows[len(rows)-1], file.Last) {
			t.Errorf("%s: first/last row = %v / %v, want %v / %v", file.File, rows[0], rows[len(rows)-1], file.First, file.Last)
		}
	}
	for _, file := range golden.CRLF {
		content := "\ufeff" + strings.ReplaceAll(string(mustRead(t, "testdata/gtfs/"+file.File)), "\n", "\r\n")
		if got := sha256Hex(csvRowsJSON(content)); got != file.SHA256 {
			t.Errorf("%s with CRLF and BOM: sha256 %s, want %s", file.File, got, file.SHA256)
		}
	}
	if len(golden.Cases) < 70 || len(golden.RealFiles) != 3 || len(golden.CRLF) != 3 {
		t.Errorf("golden coverage: %d cases, %d files", len(golden.Cases), len(golden.RealFiles))
	}
	t.Logf("%d edge cases, 3 real files (%d rows), 3 CRLF+BOM variants", len(golden.Cases),
		golden.RealFiles[0].Rows+golden.RealFiles[1].Rows+golden.RealFiles[2].Rows)
}

// The typed rows hold the same values as the generic rows of ParseCSV.
func TestTypedRowsMatchParseCSV(t *testing.T) {
	s := realData(t)
	stops := ParseCSV(string(mustRead(t, "testdata/gtfs/stops.txt")))
	for i, stop := range s.GetStopsData() {
		row := stops[i]
		if stop.StopID != row["stop_id"] || stop.StopName != row["stop_name"] || stop.StopLat != row["stop_lat"] ||
			stop.StopLon != row["stop_lon"] || stop.LocationType != row["location_type"] || stop.ParentStation != row["parent_station"] {
			t.Fatalf("stop %d = %+v, row %v", i, stop, row)
		}
	}
	transfers := ParseCSV(string(mustRead(t, "testdata/gtfs/transfers.txt")))
	for i, transfer := range s.GetTransfersData() {
		if transfer.FromStopID != transfers[i]["from_stop_id"] || transfer.ToStopID != transfers[i]["to_stop_id"] {
			t.Fatalf("transfer %d = %+v, row %v", i, transfer, transfers[i])
		}
	}
	routes := ParseCSV(string(mustRead(t, "testdata/gtfs/routes.txt")))
	for i, route := range s.GetRoutesData() {
		row := routes[i]
		if route.RouteID != row["route_id"] || route.RouteShortName != row["route_short_name"] || route.RouteLongName != row["route_long_name"] ||
			route.RouteDesc != row["route_desc"] || route.RouteColor != row["route_color"] || route.RouteTextColor != row["route_text_color"] {
			t.Fatalf("route %d = %+v, row %v", i, route, row)
		}
	}
	if len(stops) != len(s.GetStopsData()) || len(transfers) != len(s.GetTransfersData()) || len(routes) != len(s.GetRoutesData()) {
		t.Errorf("row counts differ")
	}
}

// Case pairs that Unicode 18 added. The golden files were recorded with a Node
// version that knows them (26, ICU 79); Go's unicode package (Unicode 17) does not.
var unicode18 = map[rune]bool{
	0x0277: true, 0xA7DD: true, 0x027C: true, 0xA7E2: true, 0xAB4B: true, 0xAB6C: true, 0xAB4C: true, 0xAB6D: true,
	0x1DF95: true,
}

func isUnicode18(cp rune) bool {
	return unicode18[cp] || (cp >= 0x1DF40 && cp <= 0x1DF7F)
}

// assigned reports whether Go's Unicode tables know the code point at all.
func assigned(cp rune) bool {
	return !unicode.Is(unicode.Categories["Cn"], cp)
}

func TestGoldenConversions(t *testing.T) {
	var golden struct {
		Unicode     string              `json:"unicode"`
		Lower       [][]json.RawMessage `json:"lower"`
		Upper       [][]json.RawMessage `json:"upper"`
		SigmaRuns   [][]json.RawMessage `json:"sigmaRuns"`
		CaseStrings [][]string          `json:"caseStrings"`
		Numbers     [][]string          `json:"numbers"`
		ParseInts   [][]string          `json:"parseInts"`
		UTF8        [][]string          `json:"utf8"`
		JSON        [][]json.RawMessage `json:"json"`
	}
	goldenFile(t, "conversions.json", &golden)

	t.Run("toLowerCase and toUpperCase of every code point", func(t *testing.T) {
		f := &failures{t: t}
		check := func(name string, entries [][]json.RawMessage, convert func(string) string) {
			want := map[rune]string{}
			for _, e := range entries {
				want[decode[rune](t, e[0])] = decode[string](t, e[1])
			}
			skipped := 0
			for cp := rune(0); cp <= utf8.MaxRune; cp++ {
				if cp >= 0xD800 && cp <= 0xDFFF {
					continue
				}
				expected, changes := want[cp]
				if !changes {
					expected = string(cp)
				}
				if got := convert(string(cp)); got != expected {
					if isUnicode18(cp) {
						skipped++
						continue
					}
					f.add("%s(U+%04X) = %+q, want %+q", name, cp, got, expected)
				}
			}
			t.Logf("%s: 1,112,064 code points, %d change; %d Unicode 18 additions differ (Go has Unicode 17)", name, len(want), skipped)
			if skipped > 45 {
				t.Errorf("%s: %d code points skipped", name, skipped)
			}
		}
		check("ToLowerCase", golden.Lower, ToLowerCase)
		check("ToUpperCase", golden.Upper, ToUpperCase)
		f.done()
	})

	t.Run("final sigma classes of every code point", func(t *testing.T) {
		// 'c' cased, 'i' case-ignorable, 'n' neither: decides whether a sigma before or after is final
		f := &failures{t: t}
		different := 0
		for i, run := range golden.SigmaRuns {
			first, class := decode[rune](t, run[0]), decode[string](t, run[1])
			last := rune(utf8.MaxRune)
			if i+1 < len(golden.SigmaRuns) {
				last = decode[rune](t, golden.SigmaRuns[i+1][0]) - 1
			}
			for cp := first; cp <= last; cp++ {
				if cp >= 0xD800 && cp <= 0xDFFF {
					continue
				}
				got := "n"
				if isCaseIgnorable(cp) {
					got = "i"
				} else if isCased(cp) {
					got = "c"
				}
				if got != class {
					different++
					if !isUnicode18(cp) && assigned(cp) {
						f.add("U+%04X is %q for final sigma, want %q", cp, got, class)
					}
				}
			}
		}
		f.done()
		t.Logf("%d runs; %d code points differ, all of them unassigned before Unicode 18", len(golden.SigmaRuns), different)
	})

	t.Run("toLowerCase and toUpperCase of strings", func(t *testing.T) {
		for _, c := range golden.CaseStrings {
			if got := ToLowerCase(c[0]); got != c[1] {
				t.Errorf("ToLowerCase(%+q) = %+q, want %+q", c[0], got, c[1])
			}
			if got := ToUpperCase(c[0]); got != c[2] {
				t.Errorf("ToUpperCase(%+q) = %+q, want %+q", c[0], got, c[2])
			}
		}
	})

	numStr := func(x float64) string {
		if x == 0 && math.Signbit(x) {
			return "-0"
		}
		return compat.NumStr(x)
	}
	t.Run("Number", func(t *testing.T) {
		for _, c := range golden.Numbers {
			if got := numStr(ToNumber(c[0])); got != c[1] {
				t.Errorf("ToNumber(%q) = %s, want %s", c[0], got, c[1])
			}
		}
	})
	t.Run("parseInt", func(t *testing.T) {
		for _, c := range golden.ParseInts {
			if got := numStr(parseInt(c[0])); got != c[1] {
				t.Errorf("parseInt(%q) = %s, want %s", c[0], got, c[1])
			}
		}
	})

	t.Run("UTF-8 decoding", func(t *testing.T) {
		invalid := 0
		for _, c := range golden.UTF8 {
			raw, err := hex.DecodeString(c[0])
			if err != nil {
				t.Fatal(err)
			}
			if !utf8.Valid(raw) {
				invalid++
			}
			if got := decodeUTF8(raw); got != c[1] {
				t.Errorf("decodeUTF8(%s) = %+q, want %+q", c[0], got, c[1])
			}
		}
		if invalid < 2000 {
			t.Errorf("only %d ill-formed inputs", invalid)
		}
	})

	t.Run("JSON parsing and writing", func(t *testing.T) {
		throws := 0
		for _, c := range golden.JSON {
			text := decode[string](t, c[0])
			value, err := parseJSON(text)
			if strings.HasPrefix(string(c[1]), "{") { // {"throws":"SyntaxError"}
				throws++
				if err == nil {
					t.Errorf("parseJSON(%q) = %v, the reference server rejects it", text, value)
				}
				continue
			}
			if err != nil {
				t.Errorf("parseJSON(%q): %v", text, err)
				continue
			}
			if got, want := string(stringifyJSON(value)), decode[string](t, c[1]); got != want {
				t.Errorf("stringify(parse(%q)) = %s, want %s", text, got, want)
			}
		}
		if throws < 30 {
			t.Errorf("only %d invalid texts", throws)
		}
	})

	t.Logf("conversions.json was generated with Unicode %s", golden.Unicode)
}

func TestGoldenSetStations(t *testing.T) {
	var golden struct {
		Probes []string            `json:"probes"`
		Cases  [][]json.RawMessage `json:"cases"`
	}
	goldenFile(t, "setstations.json", &golden)

	// probe is what the generator records for every probe ID after loading the rows
	probe := func(s *Service) string {
		rows := make([]any, len(golden.Probes))
		for i, id := range golden.Probes {
			info := json.RawMessage("null")
			if station := s.GetStationInfo(id); station != nil {
				info = compat.MustMarshal(station)
			}
			complex := []string{}
			for _, station := range s.GetComplexStations(id) {
				complex = append(complex, station.StopID+"/"+station.Name)
			}
			var label any
			if text, ok := s.DirectionLabel(id); ok {
				label = text
			}
			rows[i] = []any{info, complex, s.GetComplexRoutes(id), label}
		}
		return string(compat.MustMarshal(rows))
	}

	throws, viaPublic := 0, 0
	for _, c := range golden.Cases {
		text := decode[string](t, c[0])
		value, err := parseJSON(text)
		if err != nil {
			t.Fatalf("rows %s: %v", text, err)
		}
		rows := value.([]any)

		s := New(newTestEnv(t).env)
		err = s.setStations(rows)
		if strings.HasPrefix(string(c[1]), "{") { // {"throws":"TypeError"}
			throws++
			if err == nil {
				t.Errorf("setStations(%s) succeeded, the reference server throws", text)
			}
			if len(s.stationData().byStopID) != 0 {
				t.Errorf("setStations(%s) failed but changed the station list", text)
			}
			continue
		}
		if err != nil {
			t.Errorf("setStations(%s): %v", text, err)
			continue
		}
		if got := probe(s); got != string(c[1]) {
			t.Errorf("after setStations(%s):\n  %s\nreference:\n  %s", text, got, c[1])
		}

		// The exported SetStations takes the rows as encoding/json decodes them
		var maps []map[string]any
		if json.Unmarshal([]byte(text), &maps) != nil {
			continue // a row that is not an object: only the cache or the API can deliver that
		}
		viaPublic++
		public := New(newTestEnv(t).env)
		if err := public.SetStations(maps); err != nil {
			t.Errorf("SetStations(%s): %v", text, err)
		} else if got := probe(public); got != string(c[1]) {
			t.Errorf("after SetStations(%s):\n  %s\nreference:\n  %s", text, got, c[1])
		}
	}
	if len(golden.Cases) < 200 || throws < 8 || viaPublic < 180 {
		t.Errorf("golden coverage: %d cases, %d throwing, %d through SetStations", len(golden.Cases), throws, viaPublic)
	}
	t.Logf("%d row sets x %d probes (%d throwing, %d also through SetStations)", len(golden.Cases), len(golden.Probes), throws, viaPublic)
}
