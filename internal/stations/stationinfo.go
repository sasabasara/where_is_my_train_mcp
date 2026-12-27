package stations

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"whereismytrain/internal/compat"
)

// MTA Subway Stations (data.ny.gov). One row per GTFS parent station; gtfs_stop_id matches
// stops.txt parent stop_ids exactly (496/496 as of 2026-09). Adds what GTFS lacks:
// station complexes, platform direction labels, ADA status, and daytime routes.
const (
	stationsURL          = "https://data.ny.gov/resource/39hk-dx4f.json?$limit=5000"
	stationsCacheTTLMs   = 30 * 24 * 60 * 60 * 1000
	stationsFetchTimeout = 10 * time.Second
	stationsRetryMs      = 60 * 60 * 1000
)

func (s *Service) stationsCacheFile() string {
	return filepath.Join(s.env.CacheDir, "stations", "stations.json")
}

// stationSnapshot is one loaded station list. It is immutable.
type stationSnapshot struct {
	byStopID    map[string]*StationInfo
	byComplexID map[string][]*StationInfo
}

var emptyStations = &stationSnapshot{byStopID: map[string]*StationInfo{}, byComplexID: map[string][]*StationInfo{}}

func (s *Service) stationData() *stationSnapshot {
	if snapshot := s.stations.Load(); snapshot != nil {
		return snapshot
	}
	return emptyStations
}

var adaLevels = map[string]string{"0": AccessibilityNone, "1": AccessibilityFull, "2": AccessibilityPartial}

// text returns the value if it is a string with something in it. The dataset
// writes missing text as the string "NaN" (every station without ADA notes, as
// of 2026-10).
func text(value any) (string, bool) {
	s, ok := value.(string)
	if ok && compat.Trim(s) != "" && s != "NaN" {
		return s, true
	}
	return "", false
}

// typeError reports a row or a row list that does not have the expected shape.
// Its text is the one version 1.x of this server gave for such a value.
type typeError string

func (e typeError) Error() string { return string(e) }

// toStationInfo converts one row, a decoded JSON object; get reads one of its
// properties.
//
// The dataset holds strings. Anything else in the stop ID, complex ID, name and
// borough is converted to text (valString), and null or missing is "".
func toStationInfo(get func(key string) (any, bool)) (*StationInfo, error) {
	str := func(key string) string {
		value, ok := get(key)
		if !ok || plainValue(value) == nil {
			return ""
		}
		return valString(value)
	}

	// Separated by spaces; empty items are dropped
	routes := []string{}
	if value, ok := get("daytime_routes"); ok && plainValue(value) != nil {
		list, isString := value.(string)
		if !isString {
			return nil, typeError("(row.daytime_routes ?? \"\").split is not a function")
		}
		for _, route := range strings.Split(list, " ") {
			if route != "" {
				routes = append(routes, route)
			}
		}
	}

	northValue, _ := get("north_direction_label")
	northLabel, ok := text(northValue)
	if !ok {
		northLabel = "Northbound"
	}
	southValue, _ := get("south_direction_label")
	southLabel, ok := text(southValue)
	if !ok {
		southLabel = "Southbound"
	}

	// Accessibility is "none" for a missing or unknown ada value
	adaKey := "undefined"
	if value, ok := get("ada"); ok {
		adaKey = valString(value)
	}
	accessibility, ok := adaLevels[adaKey]
	if !ok {
		accessibility = AccessibilityNone
	}

	var notes *string
	notesValue, _ := get("ada_notes")
	if note, ok := text(notesValue); ok {
		notes = &note
	}

	lat, hasLat := get("gtfs_latitude")
	lon, hasLon := get("gtfs_longitude")

	return &StationInfo{
		StopID:             str("gtfs_stop_id"),
		ComplexID:          str("complex_id"),
		Name:               str("stop_name"),
		Borough:            str("borough"),
		Routes:             slices.Clip(routes),
		NorthLabel:         northLabel,
		SouthLabel:         southLabel,
		Accessibility:      accessibility,
		AccessibilityNotes: notes,
		Lat:                valNumber(lat, hasLat),
		Lon:                valNumber(lon, hasLon),
	}, nil
}

// SetStations replaces the station list with the rows of the MTA Subway Stations
// dataset, as decoded from JSON (keys such as "gtfs_stop_id", "complex_id",
// "stop_name", "daytime_routes"). Rows without a gtfs_stop_id are skipped.
//
// It fails for a null row, or a daytime_routes that is neither text nor missing.
// The list is then left as it was.
func (s *Service) SetStations(rows []map[string]any) error {
	list := make([]any, len(rows))
	for i, row := range rows {
		if row != nil {
			list[i] = row
		}
	}
	return s.setStations(list)
}

// setStations takes the rows as any decoded JSON values.
func (s *Service) setStations(rows []any) error {
	var stations []*StationInfo
	for _, row := range rows {
		if plainValue(row) == nil {
			return typeError("Cannot read properties of null (reading 'gtfs_stop_id')")
		}
		get := func(key string) (any, bool) { return valProperty(row, key) }
		// Rows without a gtfs_stop_id are skipped
		if id, _ := get("gtfs_stop_id"); !valTruthy(id) {
			continue
		}
		station, err := toStationInfo(get)
		if err != nil {
			return err
		}
		stations = append(stations, station)
	}

	snapshot := &stationSnapshot{
		byStopID:    make(map[string]*StationInfo, len(stations)),
		byComplexID: map[string][]*StationInfo{},
	}
	for _, station := range stations {
		snapshot.byStopID[station.StopID] = station // a repeated ID keeps its last row
		snapshot.byComplexID[station.ComplexID] = append(snapshot.byComplexID[station.ComplexID], station)
	}
	// The lists are handed out as they are: without spare capacity, a caller's
	// append cannot write into them
	for id, list := range snapshot.byComplexID {
		snapshot.byComplexID[id] = slices.Clip(list)
	}
	s.stations.Store(snapshot)
	return nil
}

// setStationsValue is setStations for a value that may not be a list, which is
// an error.
func (s *Service) setStationsValue(rows any, present bool) error {
	list, ok := rows.([]any)
	if !ok {
		switch {
		case !present:
			return typeError("Cannot read properties of undefined (reading 'filter')")
		case plainValue(rows) == nil:
			return typeError("Cannot read properties of null (reading 'filter')")
		}
		return typeError("rows.filter is not a function")
	}
	return s.setStations(list)
}

// readCache returns the parsed cache file, or nil when it cannot be read or is
// not JSON.
func (s *Service) readCache() any {
	data, err := os.ReadFile(s.stationsCacheFile())
	if err != nil {
		return nil
	}
	cached, err := parseJSON(decodeUTF8(data))
	if err != nil {
		return nil
	}
	return cached
}

// loadStationInfo loads the list from a fresh cache file, else from the network,
// else from the stale cache file.
func (s *Service) loadStationInfo(ctx context.Context) error {
	cached := s.readCache()
	if valTruthy(cached) {
		fetchedAt := valNumber(valProperty(cached, "fetchedAt"))
		if float64(s.env.NowMs())-fetchedAt < stationsCacheTTLMs {
			if err := s.setStationsValue(valProperty(cached, "rows")); err != nil {
				return err
			}
			s.setInfoLoadedAt(fetchedAt)
			return nil
		}
	}

	if err := s.fetchStations(ctx); err != nil {
		s.env.Log.ErrLine("Failed to fetch MTA stations list: " + err.Error())
		// Stale cache beats nothing; with neither, callers fall back to plain GTFS behaviour
		if valTruthy(cached) {
			if err := s.setStationsValue(valProperty(cached, "rows")); err != nil {
				return err
			}
		}
		// Retry in an hour rather than on every request
		s.setInfoLoadedAt(float64(s.env.NowMs() - stationsCacheTTLMs + stationsRetryMs))
	}
	return nil
}

// loadStationInfoSafely turns a panic in the load into its error: the load
// runs on its own goroutine, where a panic would end the process.
func (s *Service) loadStationInfoSafely(ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return s.loadStationInfo(ctx)
}

func (s *Service) setInfoLoadedAt(ms float64) {
	s.infoMu.Lock()
	s.infoLoadedAt = ms
	s.infoMu.Unlock()
}

// fetchStations downloads the station list, uses it, and writes it to the cache
// file. Any error (also one from writing the cache, after the new list is already
// in use) sends loadStationInfo to its fallback.
func (s *Service) fetchStations(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, stationsFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stationsURL, nil)
	if err != nil {
		return err
	}
	res, err := s.env.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if !responseOK(res) {
		return httpStatusError(res)
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	parsed, err := parseJSON(decodeUTF8(stripBOM(body)))
	if err != nil {
		return err
	}
	rows, isArray := parsed.([]any)
	if !isArray || len(rows) == 0 {
		return errors.New("Invalid stations data")
	}

	if err := s.setStations(rows); err != nil {
		return err
	}
	loadedAt := s.env.NowMs()
	s.setInfoLoadedAt(float64(loadedAt))
	file := s.stationsCacheFile()
	if err := os.MkdirAll(filepath.Dir(file), 0o777); err != nil {
		return err
	}
	cache := compat.NewObject().Set("fetchedAt", float64(loadedAt)).Set("rows", rows)
	return os.WriteFile(file, stringifyJSON(cache), 0o666)
}

// EnsureStationInfoLoaded loads the station list from the cache file, or from
// data.ny.gov when the cache is missing or older than 30 days. Concurrent callers
// share one load. A failed download is not an error: the stale cache is used if
// there is one (otherwise the tools fall back to plain GTFS behaviour) and the
// next attempt is an hour later.
//
// The error is non-nil only when the cache file is JSON but its rows are not a
// list of valid rows. A cancelled ctx returns ctx.Err() to that caller; the
// shared load carries on.
func (s *Service) EnsureStationInfoLoaded(ctx context.Context) error {
	s.infoMu.Lock()
	if s.infoLoadedAt > 0 && float64(s.env.NowMs())-s.infoLoadedAt < stationsCacheTTLMs {
		s.infoMu.Unlock()
		return nil
	}
	call := s.infoLoading
	if call == nil {
		call = &inflight{done: make(chan struct{})}
		s.infoLoading = call
		go func() {
			err := s.loadStationInfoSafely(context.WithoutCancel(ctx))
			s.infoMu.Lock()
			s.infoLoading = nil
			s.infoMu.Unlock()
			call.err = err
			close(call.done)
		}()
	}
	s.infoMu.Unlock()

	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// MarkStationInfoLoaded makes EnsureStationInfoLoaded a no-op for the next 30
// days of the env clock, keeping whatever SetStations installed. It is for
// tests.
func (s *Service) MarkStationInfoLoaded() {
	s.setInfoLoadedAt(float64(s.env.NowMs()))
}

// GetStationInfo returns the station of a stop ID; a platform suffix (one
// trailing N or S) is ignored. nil when the station list does not have it.
func (s *Service) GetStationInfo(stopID string) *StationInfo {
	return s.stationData().getStationInfo(stopID)
}

func (d *stationSnapshot) getStationInfo(stopID string) *StationInfo {
	return d.byStopID[trimPlatformSuffix(stopID)]
}

// trimPlatformSuffix removes one trailing N or S.
func trimPlatformSuffix(stopID string) string {
	if n := len(stopID); n > 0 && (stopID[n-1] == 'N' || stopID[n-1] == 'S') {
		return stopID[:n-1]
	}
	return stopID
}

// GetComplexStations returns all stations in the same complex (connected by free
// transfers), including the given one. Empty when the station list does not have
// the stop.
func (s *Service) GetComplexStations(stopID string) []*StationInfo {
	return s.stationData().getComplexStations(stopID)
}

func (d *stationSnapshot) getComplexStations(stopID string) []*StationInfo {
	info := d.getStationInfo(stopID)
	if info == nil {
		return []*StationInfo{}
	}
	if complex, ok := d.byComplexID[info.ComplexID]; ok {
		return complex
	}
	return []*StationInfo{info}
}

// GetComplexRoutes returns the daytime routes across a whole complex, e.g.
// Times Sq → 1 2 3 7 A C E N Q R W S.
func (s *Service) GetComplexRoutes(stopID string) []string {
	var routes []string
	for _, station := range s.GetComplexStations(stopID) {
		routes = append(routes, station.Routes...)
	}
	return SortRoutes(compat.Unique(routes))
}

// SortRoutes returns a sorted copy with the numbered lines first, then in
// English collation order with numbers compared by value.
func SortRoutes(routes []string) []string {
	sorted := make([]string, len(routes))
	copy(sorted, routes)
	slices.SortStableFunc(sorted, func(a, b string) int {
		an, bn := startsWithDigit(a), startsWithDigit(b)
		if an != bn {
			if an {
				return -1
			}
			return 1
		}
		return localeCompareEnNumeric(a, b)
	})
	return sorted
}

func startsWithDigit(s string) bool { return s != "" && s[0] >= '0' && s[0] <= '9' }

// RouteMatchesLine reports whether a GTFS-RT route_id belongs to a user-facing
// line name. "6" also matches the 6X express; "S" matches the three shuttles
// (GS/FS/H); "SIR" matches SI. An empty routeID matches nothing.
func RouteMatchesLine(routeID, line string) bool {
	if routeID == "" {
		return false
	}
	l := ToUpperCase(compat.Trim(line))
	r := ToUpperCase(routeID)
	if r == l || r == l+"X" {
		return true
	}
	if l == "S" {
		return r == "GS" || r == "FS" || r == "H"
	}
	if l == "SIR" || l == "SI" {
		return r == "SI"
	}
	return false
}

var reExpressRoute = regexp.MustCompile(`^([0-9A-Z])X$`)

// RiderLine returns what riders call a feed route ID. The three shuttles (GS,
// FS, H) are all "S", SI is "SIR", and the express variants 6X, 7X and FX are
// their line with express true.
func RiderLine(routeID string) (line string, express bool) {
	r := ToUpperCase(compat.Trim(routeID))
	if r == "GS" || r == "FS" || r == "H" {
		return "S", false
	}
	if r == "SI" {
		return "SIR", false
	}
	if m := reExpressRoute.FindStringSubmatch(r); m != nil {
		return m[1], true
	}
	return r, false
}

// RiderLines returns the rider line names for feed route IDs, deduplicated and
// in display order (["6X", "FS"] → ["6", "S"]).
func RiderLines(routeIDs []string) []string {
	lines := make([]string, len(routeIDs))
	for i, id := range routeIDs {
		lines[i], _ = RiderLine(id)
	}
	return SortRoutes(compat.Unique(lines))
}

// StationServesLine reports whether a station's daytime routes include the line
// (the dataset uses "S" for shuttles and "SIR").
func StationServesLine(station *StationInfo, line string) bool {
	l := strings.TrimSuffix(ToUpperCase(compat.Trim(line)), "X")
	normalized := l
	if l == "SI" {
		normalized = "SIR"
	} else if l == "GS" || l == "FS" || l == "H" {
		normalized = "S"
	}
	return slices.Contains(station.Routes, normalized)
}

// boroughCodes are the boroughs as a rider writes them, normalized like station names, with the
// dataset's code for each.
var boroughCodes = map[string]string{
	"manhattan": "M", "brooklyn": "Bk", "queens": "Q", "bronx": "Bx", "the bronx": "Bx", "staten island": "SI",
}

// BoroughCode returns the borough (as in StationInfo.Borough) that a rider's location names. ok is
// false for any other location.
func BoroughCode(location string) (code string, ok bool) {
	code, ok = boroughCodes[NormalizeStationName(location)]
	return code, ok
}

// LineServesBorough reports whether the line stops at a station in the borough (a code as in
// StationInfo.Borough) during the day. False when the station list is not loaded.
func (s *Service) LineServesBorough(line, borough string) bool {
	for _, station := range s.stationData().byStopID {
		if station.Borough == borough && StationServesLine(station, line) {
			return true
		}
	}
	return false
}

const lastStop = "Last Stop"

// DirectionLabel returns the platform direction label for a stop ID ending in N
// or S, e.g. "635N" → "Uptown". ok is false for any other stop ID.
//
// At a terminal the dataset labels one direction "Last Stop" (at 34 St-Hudson Yards, the one
// trains leave in). Arrivals never include trains ending their run, so a terminal uses the
// label of the direction trains depart in: "Queens" for both 726N and 726S.
func (s *Service) DirectionLabel(stopID string) (label string, ok bool) {
	return s.stationData().directionLabel(stopID)
}

func (d *stationSnapshot) directionLabel(stopID string) (string, bool) {
	if stopID == "" {
		return "", false
	}
	suffix := stopID[len(stopID)-1]
	if suffix != 'N' && suffix != 'S' {
		return "", false
	}
	info := d.getStationInfo(stopID)
	if info == nil {
		if suffix == 'N' {
			return "Northbound", true
		}
		return "Southbound", true
	}
	label, other := info.SouthLabel, info.NorthLabel
	if suffix == 'N' {
		label, other = info.NorthLabel, info.SouthLabel
	}
	if label == lastStop && other != lastStop {
		return other, true
	}
	return label, true
}

var (
	reDirectionLead = regexp.MustCompile(`^((to|towards?|the)[` + compat.Space + `]+)+`)
	reInOutbound    = regexp.MustCompile(`^(in|out)bound$`)
	reBoundSuffix   = regexp.MustCompile(`[` + compat.Space + `\-]*bound$`)
)

// NormalizeDirection reduces a rider's direction to its key words.
// "Manhattan-bound", "to the Bronx", "northbound" → "manhattan", "bronx",
// "north". "Inbound"/"outbound" are MTA platform labels and stay as they are.
func NormalizeDirection(requested string) string {
	q := replaceFirst(reDirectionLead, ToLowerCase(compat.Trim(requested)), "")
	if !reInOutbound.MatchString(q) {
		q = replaceFirst(reBoundSuffix, q, "")
	}
	return compat.Trim(q)
}

// replaceFirst replaces only the first match of re.
func replaceFirst(re *regexp.Regexp, s, replacement string) string {
	loc := re.FindStringIndex(s)
	if loc == nil {
		return s
	}
	return s[:loc[0]] + replacement + s[loc[1]:]
}

// CompassDirection returns "N" for "N", "north" and "northbound", "S" for the
// same for south, and "" for anything else.
func CompassDirection(requested string) string {
	return compassOf(NormalizeDirection(requested))
}

// compassOf is CompassDirection for a direction that is already normalized.
func compassOf(q string) string {
	switch q {
	case "n", "north":
		return "N"
	case "s", "south":
		return "S"
	}
	return ""
}

// DirectionMatches reports whether a platform matches what the rider asked for.
// It checks north/south, else the MTA label ("uptown" ⊂ "Uptown & The Bronx",
// "queens", "coney island").
func (s *Service) DirectionMatches(stopID, requested string) bool {
	q := NormalizeDirection(requested)
	if compass := compassOf(q); compass != "" {
		return strings.HasSuffix(stopID, compass)
	}
	label, _ := s.DirectionLabel(stopID)
	return q != "" && strings.Contains(ToLowerCase(label), q)
}

// StationServesLine is the package function StationServesLine, for callers
// that hold a Service.
func (s *Service) StationServesLine(station *StationInfo, line string) bool {
	return StationServesLine(station, line)
}

func (d *stationSnapshot) complexOf(stopID string) (string, bool) {
	info := d.getStationInfo(stopID)
	if info == nil || info.ComplexID == "" {
		return "", false
	}
	return info.ComplexID, true
}
