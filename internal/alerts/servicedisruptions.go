package alerts

// Port of src/services/serviceDisruptions.ts.

import (
	"strings"
	"unicode/utf16"

	"whereismytrain/internal/feeds"
	"whereismytrain/internal/jsx"
	"whereismytrain/internal/nyctime"
	"whereismytrain/internal/stations"
)

// DisruptionInfo is one disruption in the service_disruptions output. The
// field order is the key order of the TypeScript object.
type DisruptionInfo struct {
	Lines     []string `json:"lines"`
	Severity  string   `json:"severity"`
	Category  string   `json:"category"`
	AlertType any      `json:"alertType"`
	Title     string   `json:"title"`
	// Description is nil (null) when the alert has none.
	Description *string `json:"description"`
	// AffectedStations are station names; a stop ID static GTFS does not know
	// (or a stop_id that is not a string) is shown as the feed has it.
	AffectedStations []feeds.Value `json:"affectedStations"`
	ActiveUntil      *string       `json:"activeUntil"`
}

// The system-wide overview lists every disruption; full planned-work text for all of them
// runs to thousands of tokens. A line or location query gets the full text.
const overviewDescriptionChars = 300

// shorten is shorten(text): at most 300 UTF-16 units, cut at the last space,
// with an ellipsis.
func shorten(text *string) *string {
	if text == nil || *text == "" || jsx.Len(*text) <= overviewDescriptionChars {
		return text
	}
	cut := utf16.Encode([]rune(*text))[:overviewDescriptionChars]
	// cut.lastIndexOf(' ')
	lastSpace := -1
	for i := len(cut) - 1; i >= 0; i-- {
		if cut[i] == ' ' {
			lastSpace = i
			break
		}
	}
	if lastSpace > 0 {
		cut = cut[:lastSpace]
	}
	short := strings.TrimRightFunc(string(utf16.Decode(cut)), jsx.IsSpace) + "…"
	return &short
}

// DisruptionParams are the service_disruptions arguments that Analyze reads
// (ServiceDisruptionsArgs). An empty string is "not given": the TypeScript
// only tests them for truthiness.
type DisruptionParams struct {
	Line     string
	Location string
	Severity string
}

// Counts is the number of disruptions per severity.
type Counts struct {
	Total    int `json:"total"`
	Critical int `json:"critical"`
	Major    int `json:"major"`
	Minor    int `json:"minor"`
	Planned  int `json:"planned"`
}

// System statuses of an Analysis. The service_disruptions tool adds a fourth,
// "no_trains_reported".
const (
	StatusNormal         = "normal"
	StatusServiceChanges = "service_changes"
	StatusDisrupted      = "disrupted"
)

// Analysis is the result of Analyze. The field order is the key order of the
// TypeScript object.
type Analysis struct {
	Timestamp             int64            `json:"timestamp"`
	Timezone              string           `json:"timezone"`
	FilteredLine          *string          `json:"filteredLine"`
	FilteredLocation      *string          `json:"filteredLocation"`
	FilteredSeverity      *string          `json:"filteredSeverity"`
	SystemStatus          string           `json:"systemStatus"`
	Counts                Counts           `json:"counts"`
	Disruptions           []DisruptionInfo `json:"disruptions"`
	DescriptionsShortened bool             `json:"descriptionsShortened"`
	ServiceNote           *string          `json:"serviceNote"`
}

// Analyze is ServiceDisruptionAnalyzer.analyze(params, alerts).
//
// alerts are the currently active alerts, already filtered by line/severity and sorted most
// severe first.
//
// The error is non-nil where the TypeScript throws: an alert with a route_id
// or (with a location) a stop_id that is not a string, or an end time that is
// not a valid date.
func (s *Service) Analyze(params DisruptionParams, alerts []*SubwayAlert) (*Analysis, error) {
	serviceContext := nyctime.GetServiceContext(s.env.Now())
	disruptions := make([]DisruptionInfo, 0, len(alerts))
	for _, alert := range alerts {
		d, err := s.toDisruption(alert)
		if err != nil {
			return nil, err
		}
		disruptions = append(disruptions, d)
	}

	if params.Location != "" {
		// Normalized like station names and matched at a word start, so "union square" and
		// "14th street" match "14 St-Union Sq" (but "14th street" doesn't match "114 St")
		q := " " + stations.NormalizeStationName(params.Location)
		mentions := func(text string) bool {
			return strings.Contains(" "+stations.NormalizeStationName(text), q)
		}
		kept := make([]DisruptionInfo, 0, len(disruptions))
		for _, d := range disruptions {
			found := false
			for _, station := range d.AffectedStations {
				name, ok := station.Str()
				if !ok {
					return nil, TypeError("name.toLowerCase is not a function")
				}
				if mentions(name) {
					found = true
					break
				}
			}
			// mentions(d.description) with text ?? ''
			if found || mentions(d.Title) || mentions(deref(d.Description)) {
				kept = append(kept, d)
			}
		}
		disruptions = kept
	}

	descriptionsShortened := false
	if params.Line == "" && params.Location == "" {
		for _, d := range disruptions {
			if jsx.Len(deref(d.Description)) > overviewDescriptionChars {
				descriptionsShortened = true
				break
			}
		}
	}
	if descriptionsShortened {
		for i := range disruptions {
			disruptions[i].Description = shorten(disruptions[i].Description)
		}
	}

	count := func(severity string) int {
		n := 0
		for _, d := range disruptions {
			if d.Severity == severity {
				n++
			}
		}
		return n
	}
	counts := Counts{
		Total:    len(disruptions),
		Critical: count(SeverityCritical),
		Major:    count(SeverityMajor),
		Minor:    count(SeverityMinor),
		Planned:  count(SeverityPlanned),
	}

	systemStatus := StatusNormal
	if counts.Critical+counts.Major > 0 {
		systemStatus = StatusDisrupted
	} else if counts.Total > 0 {
		systemStatus = StatusServiceChanges
	}

	return &Analysis{
		Timestamp:             s.env.NowMs(),
		Timezone:              "America/New_York",
		FilteredLine:          orNull(params.Line),
		FilteredLocation:      orNull(params.Location),
		FilteredSeverity:      orNull(params.Severity),
		SystemStatus:          systemStatus,
		Counts:                counts,
		Disruptions:           disruptions,
		DescriptionsShortened: descriptionsShortened,
		ServiceNote:           orNull(serviceContext.ServiceNote),
	}, nil
}

// toDisruption is ServiceDisruptionAnalyzer.toDisruption(alert).
func (s *Service) toDisruption(alert *SubwayAlert) (DisruptionInfo, error) {
	// alert.affectedStopIds.map(getStopName): a stop ID that is not a string
	// is in no Map of stops and stays as it is
	names := make([]feeds.Value, len(alert.AffectedStopIDs))
	for i, stopID := range alert.AffectedStopIDs {
		if id, ok := stopID.Str(); ok {
			names[i] = feeds.StringValue(s.stations.GetStopName(id))
		} else {
			names[i] = stopID
		}
	}

	lines, err := alert.RiderLines()
	if err != nil {
		return DisruptionInfo{}, err
	}
	title := alert.Header
	if title == "" {
		title = "Service Alert"
	}
	// alert.activePeriod?.end ? nycIso(alert.activePeriod.end) : null
	var activeUntil *string
	if p := alert.ActivePeriod; p != nil && p.End != nil && truthy(*p.End) {
		iso, err := nyctime.NycIsoNumber(*p.End)
		if err != nil {
			return DisruptionInfo{}, err
		}
		activeUntil = &iso
	}

	return DisruptionInfo{
		Lines:            lines,
		Severity:         alert.Severity,
		Category:         alert.Category,
		AlertType:        alert.AlertType,
		Title:            title,
		Description:      alert.Description,
		AffectedStations: uniqueValues(names),
		ActiveUntil:      activeUntil,
	}, nil
}

// truthy is the JavaScript truth value of a number: false for 0 and NaN.
func truthy(n float64) bool { return n != 0 && n == n }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// orNull is `text || null`.
func orNull(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}
