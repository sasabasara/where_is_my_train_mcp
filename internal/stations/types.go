package stations

import (
	"math"

	"whereismytrain/internal/jsx"
)

// Rows of the static GTFS files. In the TypeScript they are untyped objects
// keyed by the CSV header; here they carry the columns the server reads. A
// value is "" when the row is short or the file has no such column.

// Stop is a row of stops.txt.
type Stop struct {
	StopID        string `json:"stop_id"`
	StopName      string `json:"stop_name"`
	StopLat       string `json:"stop_lat"`
	StopLon       string `json:"stop_lon"`
	LocationType  string `json:"location_type"` // "1" for a parent station, "" for a platform
	ParentStation string `json:"parent_station"`
}

// Transfer is a row of transfers.txt.
type Transfer struct {
	FromStopID string `json:"from_stop_id"`
	ToStopID   string `json:"to_stop_id"`
}

// Route is a row of routes.txt: line names and colors.
type Route struct {
	RouteID        string `json:"route_id"`         // feed route ID, e.g. "6X", "GS"
	RouteShortName string `json:"route_short_name"` // what riders see, e.g. "6", "S"
	RouteLongName  string `json:"route_long_name"`
	RouteDesc      string `json:"route_desc"`
	RouteColor     string `json:"route_color"`
	RouteTextColor string `json:"route_text_color"`
}

// The ways a station name can match a query, best first.
const (
	MatchExact           = "exact"
	MatchNormalized      = "normalized"
	MatchPartialWord     = "partial_word"
	MatchPartialStarts   = "partial_starts"
	MatchPartialContains = "partial_contains"
)

// StationMatch is one station found by FindBestMatches (src/types/index.ts).
type StationMatch struct {
	StopID        string `json:"stop_id"`
	StopName      string `json:"stop_name"`
	Score         int    `json:"score"`
	MatchType     string `json:"matchType"`
	IsHub         bool   `json:"isHub"`
	LocationType  string `json:"location_type"`
	ParentStation string `json:"parent_station"`
	StopLat       string `json:"stop_lat"`
	StopLon       string `json:"stop_lon"`
}

// StationGroup is a set of matches that are one station to a rider
// (src/types/index.ts).
type StationGroup struct {
	Name      string   `json:"name"`
	StopIDs   []string `json:"stopIds"`
	Score     int      `json:"score"`
	MatchType string   `json:"matchType"`
}

// Accessibility levels of a station (the dataset's ada column: 0, 1, 2).
const (
	AccessibilityNone    = "none"
	AccessibilityFull    = "full"
	AccessibilityPartial = "partial"
)

// StationInfo is one station of the MTA Subway Stations dataset
// (src/types/index.ts). Values handed out by a Service are shared and must not
// be modified.
type StationInfo struct {
	StopID    string `json:"stopId"`
	ComplexID string `json:"complexId"`
	Name      string `json:"name"`
	Borough   string `json:"borough"`
	// Daytime routes as the MTA labels them: "1", "A", "S" (shuttles), "SIR"
	Routes             []string `json:"routes"`
	NorthLabel         string   `json:"northLabel"`
	SouthLabel         string   `json:"southLabel"`
	Accessibility      string   `json:"accessibility"` // "full", "partial" or "none"
	AccessibilityNotes *string  `json:"accessibilityNotes"`
	// Lat and Lon are Number(text): NaN when the dataset has no usable number.
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// MarshalJSON writes the station as JSON.stringify would: a latitude or
// longitude that is NaN or infinite is null.
func (s StationInfo) MarshalJSON() ([]byte, error) {
	type plain StationInfo // no MarshalJSON: the fields as tagged
	wire := struct {
		plain
		Lat any `json:"lat"`
		Lon any `json:"lon"`
	}{plain: plain(s), Lat: jsonNumber(s.Lat), Lon: jsonNumber(s.Lon)}
	if wire.Routes == nil {
		wire.Routes = []string{}
	}
	return jsx.Marshal(wire)
}

func jsonNumber(x float64) any {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return nil
	}
	if x == 0 {
		return 0 // JSON.stringify(-0) is "0"
	}
	return x
}
