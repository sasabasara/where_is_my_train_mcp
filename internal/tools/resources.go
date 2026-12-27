package tools

// The two MCP resources, from src/index.ts (createMcpServer).

import (
	"context"

	"whereismytrain/internal/jsx"
)

// majorStationIDs is MAJOR_STATION_IDS.
//
// Major transfer complexes, each by one of its GTFS stop IDs (Times Sq, Grand Central, Herald Sq,
// Union Sq, Columbus Circle, Lexington Av/59 St, Atlantic Av-Barclays Ctr, Fulton St,
// Jay St-MetroTech, World Trade Center, Broadway Junction)
var majorStationIDs = []string{"R16", "631", "D17", "635", "A24", "R11", "235", "A38", "A41", "E01", "A51"}

// subwayLine is one line of the subway://lines resource.
type subwayLine struct {
	ID        string  `json:"id"`       // feed route ID, e.g. "6X", "GS"
	Name      string  `json:"name"`     // what riders see, e.g. "6", "S"
	LongName  string  `json:"longName"` //
	Color     *string `json:"color"`
	TextColor *string `json:"textColor"`
}

type subwayLines struct {
	Description string       `json:"description"`
	Lines       []subwayLine `json:"lines"`
}

// LinesJSON is the text of the subway://lines resource. It is built from MTA
// data (static GTFS routes.txt), so line colors and names stay current.
func (h *Handlers) LinesJSON(ctx context.Context) (string, error) {
	if err := h.stations.EnsureDataLoaded(ctx); err != nil {
		return "", err
	}
	// route.route_color ? `#${route.route_color}` : null
	color := func(hex string) *string {
		if hex == "" {
			return nil
		}
		hex = "#" + hex
		return &hex
	}
	routes := h.stations.GetRoutesData()
	lines := make([]subwayLine, len(routes))
	for i, route := range routes {
		lines[i] = subwayLine{
			ID:        route.RouteID,
			Name:      route.RouteShortName,
			LongName:  route.RouteLongName,
			Color:     color(route.RouteColor),
			TextColor: color(route.RouteTextColor),
		}
	}
	text, err := jsx.Marshal(subwayLines{Description: "NYC Subway Lines Reference (MTA static GTFS)", Lines: lines})
	return string(text), err
}

// majorStation is one complex of the subway://major-stations resource.
type majorStation struct {
	stationSummary
	// Every station name in the complex, e.g. Park Place for the 2/3 at World Trade Center
	Stations []string `json:"stations"`
}

type majorStations struct {
	Description string         `json:"description"`
	Stations    []majorStation `json:"stations"`
}

// MajorStationsJSON is the text of the subway://major-stations resource. It is
// built from MTA data (the station list), so each hub's lines stay current.
func (h *Handlers) MajorStationsJSON(ctx context.Context) (string, error) {
	if err := h.loadStaticData(ctx); err != nil {
		return "", err
	}
	list := make([]majorStation, len(majorStationIDs))
	for i, stopID := range majorStationIDs {
		var names []string
		for _, s := range h.stations.GetComplexStations(stopID) {
			names = append(names, s.Name)
		}
		list[i] = majorStation{
			stationSummary: h.describeComplex(stopID, h.stations.GetStopName(stopID)),
			Stations:       nonNil(jsx.Unique(names)),
		}
	}
	text, err := jsx.Marshal(majorStations{Description: "Major NYC Subway Transfer Stations", Stations: list})
	return string(text), err
}
