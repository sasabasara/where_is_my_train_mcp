package tools

// The tool handlers.
//
// The JSON a handler returns is compared byte for byte with recorded reference
// answers (internal/difftest): the keys and their order, null or a key left out,
// [] for an empty list. Structs below list their fields in the key order of the
// JSON; compat.Object is used where keys come and go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/alerts"
	"whereismytrain/internal/compat"
	"whereismytrain/internal/env"
	"whereismytrain/internal/feeds"
	"whereismytrain/internal/gtfsrt"
	"whereismytrain/internal/nyctime"
	"whereismytrain/internal/stations"
)

// Deps is what the tool handlers are built from.
type Deps struct {
	Env      *env.Env
	Stations *stations.Service
	Feeds    *feeds.Service
	Alerts   *alerts.Service
}

// Handlers implements the eight MCP tools and the two resources. It keeps no
// state of its own between calls and is safe for concurrent use.
type Handlers struct {
	env      *env.Env
	stations *stations.Service
	feeds    *feeds.Service
	alerts   *alerts.Service
}

// New returns the tool handlers on top of d. All four fields must be set.
func New(d Deps) *Handlers {
	return &Handlers{env: d.Env, stations: d.Stations, feeds: d.Feeds, alerts: d.Alerts}
}

var _ Caller = (*Handlers)(nil)

// Call runs the tool called name. On a returned error the MCP layer answers with
// the tool's generic "temporarily unavailable" text.
func (h *Handlers) Call(ctx context.Context, name string, args json.RawMessage) (Result, error) {
	a, err := parseArguments(args)
	if err != nil {
		return Result{}, err
	}
	switch name {
	case "find_station":
		return h.handleFindStation(ctx, a)
	case "next_trains":
		return h.handleNextTrains(ctx, a)
	case "service_status":
		return h.handleServiceStatus(ctx, a)
	case "subway_alerts":
		return h.handleSubwayAlerts(ctx, a)
	case "station_transfers":
		return h.handleStationTransfers(ctx, a)
	case "nearest_station":
		return h.handleNearestStation(ctx, a)
	case "service_disruptions":
		return h.handleServiceDisruptions(ctx, a)
	case "elevator_and_escalator_status":
		return h.handleElevatorEscalatorStatus(ctx, a)
	}
	return Result{}, fmt.Errorf("unknown tool %q", name)
}

// standardResponse is the shape of every tool answer.
type standardResponse struct {
	Status   string   `json:"status"`
	Data     any      `json:"data"`
	Message  string   `json:"message"`
	Metadata metadata `json:"metadata"`
}

type metadata struct {
	Timestamp int64  `json:"timestamp"`
	Source    string `json:"source"`
}

// createStandardResponse standardizes tool responses into a consistent JSON structure.
func (h *Handlers) createStandardResponse(data any, message string, isError bool) (Result, error) {
	status := "success"
	if isError {
		status = "error"
	}
	response := standardResponse{
		Status:  status,
		Data:    data,
		Message: message,
		Metadata: metadata{
			Timestamp: h.env.NowMs(),
			// MTA terms: tell users the data may not be real time; don't present it as accurate or timely
			Source: "MTA data feeds; may not be real time",
		},
	}
	// Compact: the client's model reads this, and indentation costs tokens
	text, err := compat.Marshal(response)
	if err != nil {
		return Result{}, err
	}
	return Result{Text: string(text), IsError: isError}, nil
}

// errorResponse is an answer with status "error", flagged isError.
func (h *Handlers) errorResponse(data any, message string) (Result, error) {
	return h.createStandardResponse(data, message, true)
}

// attempt runs most of a handler: whatever goes wrong inside body, a panic
// included, the answer is the tool's "temporarily unavailable" response.
func (h *Handlers) attempt(tool, unavailable string, body func() (Result, error)) (result Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			result, err = h.unavailable(tool, unavailable, fmt.Errorf("panic: %v", r))
		}
	}()
	result, err = body()
	if err != nil {
		return h.unavailable(tool, unavailable, err)
	}
	return result, nil
}

// unavailable is the answer of a tool that failed.
func (h *Handlers) unavailable(tool, message string, cause error) (Result, error) {
	_, _ = tool, cause
	return h.errorResponse(nil, message)
}

// both runs f and g at the same time. The result is ready when both are or as
// soon as one of them fails. The other one then runs on unobserved.
func both[A, B any](f func() (A, error), g func() (B, error)) (a A, b B, err error) {
	type outcomeA struct {
		value A
		err   error
	}
	type outcomeB struct {
		value B
		err   error
	}
	fromF := make(chan outcomeA, 1)
	fromG := make(chan outcomeB, 1)
	go func() {
		value, err := safely(f)
		fromF <- outcomeA{value, err}
	}()
	go func() {
		value, err := safely(g)
		fromG <- outcomeB{value, err}
	}()
	for range 2 {
		select {
		case out := <-fromF:
			if out.err != nil {
				return a, b, out.err
			}
			a = out.value
		case out := <-fromG:
			if out.err != nil {
				return a, b, out.err
			}
			b = out.value
		}
	}
	return a, b, nil
}

// safely runs f on a goroutine of ours: a panic there would end the process,
// so it becomes f's error.
func safely[T any](f func() (T, error)) (value T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return f()
}

// loadStaticData waits for static GTFS and the station list, loaded at the same time.
func (h *Handlers) loadStaticData(ctx context.Context) error {
	_, _, err := both(
		func() (struct{}, error) { return struct{}{}, h.stations.EnsureDataLoaded(ctx) },
		func() (struct{}, error) { return struct{}{}, h.stations.EnsureStationInfoLoaded(ctx) },
	)
	return err
}

// num is a number in the tool output. NaN and ±Infinity are written as null and
// -0 as 0.
type num float64

func (n num) MarshalJSON() ([]byte, error) {
	f := float64(n)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return []byte("null"), nil
	}
	if f == 0 {
		return []byte("0"), nil
	}
	return json.Marshal(f)
}

// String is the number as text, in the format of compat.NumStr.
func (n num) String() string { return compat.NumStr(float64(n)) }

// The protobuf feeds: an optional field that the feed did not send is a nil
// pointer, which is not the same as the field's default value.

// str is the value of an optional string field for the tests that treat
// unset and "" alike.
func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// canceledOrDeleted reports whether a trip is marked CANCELED or DELETED.
func canceledOrDeleted(trip *gtfsrt.TripDescriptor) bool {
	if trip.ScheduleRelationship == nil {
		return false
	}
	switch *trip.ScheduleRelationship {
	case gtfsrt.TripDescriptor_CANCELED, gtfsrt.TripDescriptor_DELETED:
		return true
	}
	return false
}

// skipped reports whether the train skips this stop.
func skipped(update *gtfsrt.TripUpdate_StopTimeUpdate) bool {
	return update.ScheduleRelationship != nil && *update.ScheduleRelationship == gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED
}

// noData reports whether the feed says it has no prediction for this stop.
func noData(update *gtfsrt.TripUpdate_StopTimeUpdate) bool {
	return update.ScheduleRelationship != nil && *update.ScheduleRelationship == gtfsrt.TripUpdate_StopTimeUpdate_NO_DATA
}

// eventTime is the predicted time of a stop in Unix milliseconds: the arrival,
// else the departure. ok is false when the feed has neither time.
func eventTime(update *gtfsrt.TripUpdate_StopTimeUpdate) (ms float64, ok bool) {
	if update.Arrival != nil && update.Arrival.Time != nil {
		return float64(*update.Arrival.Time) * 1000, true
	}
	if update.Departure != nil && update.Departure.Time != nil {
		return float64(*update.Departure.Time) * 1000, true
	}
	return 0, false
}

// liveTrip returns the trip of an entity that counts as a train in the feeds:
// a trip update that is not deleted, of a trip not canceled or deleted.
func liveTrip(entity *gtfsrt.FeedEntity) *gtfsrt.TripDescriptor {
	if entity.GetIsDeleted() || entity.TripUpdate == nil || entity.TripUpdate.Trip == nil {
		return nil
	}
	if canceledOrDeleted(entity.TripUpdate.Trip) {
		return nil
	}
	return entity.TripUpdate.Trip
}

// trimPlatformSuffix removes one trailing N or S.
func trimPlatformSuffix(stopID string) string {
	if n := len(stopID); n > 0 && (stopID[n-1] == 'N' || stopID[n-1] == 'S') {
		return stopID[:n-1]
	}
	return stopID
}

// liveTripsOnLine is the number of trips on a line in the trip feeds (canceled ones excluded).
// known is false when there are none but a feed is down, so "no trains"
// is only claimed when every feed answered. data is nil when the feeds could not be fetched.
func liveTripsOnLine(data *feeds.Data, line string) (trips int, known bool) {
	failedFeeds := 1
	if data != nil {
		for _, entity := range data.Entity {
			if trip := liveTrip(entity); trip != nil && stations.RouteMatchesLine(trip.GetRouteId(), line) {
				trips++
			}
		}
		failedFeeds = len(data.FeedStatus.FailedFeeds)
	}
	if trips == 0 && failedFeeds > 0 {
		return 0, false
	}
	return trips, true
}

// lineName is a line as riders say it: "B", "S", "SIR", "6 express".
func lineName(line string) string {
	name, express := stations.RiderLine(line)
	if express {
		return name + " express"
	}
	return name
}

// unknownLine returns the message for a line that is not a subway line. ok is false when there is
// nothing to say: no line was given, the line exists, or no route data is loaded to tell.
func (h *Handlers) unknownLine(line string) (message string, ok bool) {
	routes := h.stations.GetRoutesData()
	if compat.Trim(line) == "" || len(routes) == 0 {
		return "", false
	}
	ids := make([]string, len(routes))
	for i, route := range routes {
		if stations.RouteMatchesLine(route.RouteID, line) {
			return "", false
		}
		ids[i] = route.RouteID
	}
	return `"` + line + `" isn't a subway line. Lines: ` + strings.Join(stations.RiderLines(ids), " ") + ".", true
}

// servicePattern says when a line normally runs, in the MTA's words (routes.txt), e.g. the B:
// "Trains operate, weekdays only, ...". Lets a rider hear why there are no trains instead of
// "all normal". ok is false (null) when routes.txt has no description for the line.
func (h *Handlers) servicePattern(line string) (pattern string, ok bool) {
	wanted, express := stations.RiderLine(line)
	var descriptions []string
	for _, route := range h.stations.GetRoutesData() {
		routeLine, routeExpress := stations.RiderLine(route.RouteID)
		if routeLine != wanted || routeExpress != express || route.RouteDesc == "" {
			continue
		}
		if wanted == "S" {
			descriptions = append(descriptions, route.RouteLongName+": "+route.RouteDesc)
		} else {
			descriptions = append(descriptions, route.RouteDesc)
		}
	}
	if len(descriptions) == 0 {
		return "", false
	}
	return strings.Join(descriptions, " "), true
}

// knownLocation reports whether a service_disruptions location is a borough or part of a station
// name, by the rule that finds locations in alerts: normalized, and matched at a word start. It
// looks at the station data that is loaded.
func (h *Handlers) knownLocation(location string) bool {
	normalized := stations.NormalizeStationName(location)
	if _, isBorough := stations.BoroughCode(location); isBorough {
		return true
	}
	return slices.ContainsFunc(h.stations.GetStopsData(), func(stop stations.Stop) bool {
		return stop.LocationType == "1" && strings.Contains(" "+stations.NormalizeStationName(stop.StopName), " "+normalized)
	})
}

func (h *Handlers) handleServiceDisruptions(ctx context.Context, a arguments) (Result, error) {
	lineArg, err := a.stringArg("line")
	if err != nil {
		return Result{}, err
	}
	locationArg, err := a.stringArg("location")
	if err != nil {
		return Result{}, err
	}
	severityArg, err := a.stringArg("severity")
	if err != nil {
		return Result{}, err
	}

	return h.attempt("service_disruptions", "Service disruption analysis temporarily unavailable.", func() (Result, error) {
		if a.null {
			return Result{}, errors.New("Cannot read properties of null (reading 'line')")
		}
		line, location, severity := lineArg.orEmpty(), locationArg.orEmpty(), severityArg.orEmpty()
		if message, unknown := h.unknownLine(line); unknown {
			return h.errorResponse(queryData{line}, message)
		}

		activeAlerts, data, err := both(
			func() ([]*alerts.SubwayAlert, error) {
				return h.alerts.GetSubwayAlerts(ctx, alerts.AlertFilters{Line: line, Severity: severity, ActiveOnly: true})
			},
			// The trains are only needed for a line; without them the alerts are still an answer
			func() (*feeds.Data, error) {
				if line == "" {
					return nil, nil
				}
				data, err := h.feeds.FetchMTAData(ctx, false)
				if err != nil {
					return nil, nil
				}
				return data, nil
			},
		)
		if err != nil {
			return Result{}, err
		}
		analysis, err := h.alerts.Analyze(alerts.DisruptionParams{Line: line, Location: location, Severity: severity}, activeAlerts)
		if err != nil {
			return Result{}, err
		}
		// Nothing found at a place nobody knows is not "all clear" there
		if analysis.Counts.Total == 0 && stations.NormalizeStationName(location) != "" && !h.knownLocation(location) {
			// Station data that is missing or out of date is no reason to refuse: load it and look again
			if err := h.stations.EnsureDataLoaded(ctx); err != nil {
				return Result{}, err
			}
			if !h.knownLocation(location) {
				return h.errorResponse(queryData{location},
					`"`+location+`" doesn't match any station or borough, so service there can't be checked. Check the name with find_station, or leave out location for the whole system.`)
			}
		}
		result := compat.NewObject().
			Set("timestamp", analysis.Timestamp).
			Set("timezone", analysis.Timezone).
			Set("filteredLine", analysis.FilteredLine).
			Set("filteredLocation", analysis.FilteredLocation).
			Set("filteredSeverity", analysis.FilteredSeverity).
			Set("systemStatus", analysis.SystemStatus).
			Set("counts", analysis.Counts).
			Set("disruptions", analysis.Disruptions).
			Set("descriptionsShortened", analysis.DescriptionsShortened).
			Set("serviceNote", analysis.ServiceNote)
		shortened := ""
		if analysis.DescriptionsShortened {
			shortened = " (descriptions shortened; pass line or location for the full text)"
		}
		subject := "system"
		if line != "" {
			subject = line
		} else if location != "" {
			subject = location
		}
		message := "Service disruption analysis for " + subject + shortened

		// No alerts doesn't mean trains are running: the B has none on weekends
		if line != "" {
			name := lineName(line)
			running, known := liveTripsOnLine(data, line)
			if known {
				result.Set("trainsRunning", running)
			} else {
				result.Set("trainsRunning", nil)
			}
			if known && running == 0 {
				if err := h.stations.EnsureDataLoaded(ctx); err != nil {
					return Result{}, err
				}
				if analysis.SystemStatus == alerts.StatusNormal {
					result.Set("systemStatus", "no_trains_reported")
				}
				pattern, hasPattern := h.servicePattern(line)
				hint := ""
				if hasPattern && pattern != "" {
					result.Set("servicePattern", pattern)
					hint = "; servicePattern says when the line normally runs"
				} else {
					result.Set("servicePattern", nil)
				}
				message = fmt.Sprintf("No %s trains are currently reported by the MTA%s. %d alert(s) in effect for the %s",
					name, hint, analysis.Counts.Total, name)
			}
		}
		return h.createStandardResponse(result, message, false)
	})
}

// boroughs are the dataset's borough codes spelled out.
var boroughs = map[string]string{"M": "Manhattan", "Bk": "Brooklyn", "Bx": "Bronx", "Q": "Queens", "SI": "Staten Island"}

// complexAccessibility is "full" when every station of the complex is fully
// accessible, "none" when none is at all, and "partial" in between. ok is
// false (null) for an empty list.
func complexAccessibility(complex []*stations.StationInfo) (accessibility string, ok bool) {
	if len(complex) == 0 {
		return "", false
	}
	allFull, someAccess := true, false
	for _, s := range complex {
		if s.Accessibility != stations.AccessibilityFull {
			allFull = false
		}
		if s.Accessibility != stations.AccessibilityNone {
			someAccess = true
		}
	}
	switch {
	case allFull:
		return stations.AccessibilityFull, true
	case someAccess:
		return stations.AccessibilityPartial, true
	}
	return stations.AccessibilityNone, true
}

// stationSummary is the result of describeComplex.
type stationSummary struct {
	Name               string   `json:"name"`
	StopIDs            []string `json:"stopIds"`
	Lines              []string `json:"lines"`
	Borough            *string  `json:"borough"`
	Accessibility      *string  `json:"accessibility"`
	AccessibilityNotes *string  `json:"accessibilityNotes"`
}

// describeComplex is the station summary used by find_station / nearest_station / ambiguity responses.
func (h *Handlers) describeComplex(stopID, fallbackName string) stationSummary {
	complex := h.stations.GetComplexStations(stopID)
	info := h.stations.GetStationInfo(stopID)
	summary := stationSummary{
		Name:               fallbackName,
		StopIDs:            []string{stopID},
		Lines:              h.stations.GetComplexRoutes(stopID),
		AccessibilityNotes: accessibilityNotes(complex),
	}
	if len(complex) > 0 {
		summary.StopIDs = make([]string, len(complex))
		for i, s := range complex {
			summary.StopIDs[i] = s.StopID
		}
	}
	if info != nil {
		summary.Name = info.Name
		// An unknown code is shown as it is
		borough, ok := boroughs[info.Borough]
		if !ok {
			borough = info.Borough
		}
		summary.Borough = &borough
	}
	if accessibility, ok := complexAccessibility(complex); ok {
		summary.Accessibility = &accessibility
	}
	return summary
}

// accessibilityNotes is e.g. "Accessible: L, N Q R W. Not accessible: 4 5 6" for a partly
// accessible complex. nil (null) when there is nothing to say.
func accessibilityNotes(complex []*stations.StationInfo) *string {
	var notes, accessible, inaccessible []string
	for _, s := range complex {
		if s.AccessibilityNotes != nil && *s.AccessibilityNotes != "" {
			notes = append(notes, strings.Join(s.Routes, " ")+": "+*s.AccessibilityNotes)
		}
		switch s.Accessibility {
		case stations.AccessibilityFull:
			accessible = append(accessible, strings.Join(s.Routes, " "))
		case stations.AccessibilityNone:
			inaccessible = append(inaccessible, strings.Join(s.Routes, " "))
		}
	}
	if len(accessible) > 0 && len(inaccessible) > 0 {
		notes = slices.Insert(notes, 0, "Accessible: "+strings.Join(accessible, ", ")+". Not accessible: "+strings.Join(inaccessible, ", "))
	}
	joined := strings.Join(notes, "; ")
	if joined == "" {
		return nil
	}
	return &joined
}

// queryData is the { query } that error answers carry as data.
type queryData struct {
	Query string `json:"query"`
}

// foundStation is one station of the find_station answer.
type foundStation struct {
	stationSummary
	Score     int    `json:"score"`
	MatchType string `json:"matchType"`
}

type findStationResult struct {
	SearchQuery   string         `json:"searchQuery"`
	StationsFound int            `json:"stationsFound"`
	Stations      []foundStation `json:"stations"`
	Timestamp     int64          `json:"timestamp"`
}

func (h *Handlers) handleFindStation(ctx context.Context, a arguments) (Result, error) {
	queryArg, err := a.stringArg("query")
	if err != nil {
		return Result{}, err
	}
	if err := h.loadStaticData(ctx); err != nil {
		return Result{}, err
	}

	stationQuery := queryArg.trimmed()
	if stationQuery == "" {
		return h.errorResponse(nil, "Please provide a valid station name.")
	}

	return h.attempt("find_station", "Station search temporarily unavailable.", func() (Result, error) {
		matches := h.stations.FindBestMatches(stationQuery)
		groups := h.stations.GroupByComplex(matches)

		if len(groups) == 0 {
			return h.errorResponse(queryData{stationQuery},
				`No stations found matching "`+stationQuery+`". Try a different spelling or part of the name.`+nearestStationHint)
		}

		found := make([]foundStation, len(groups))
		for i, group := range groups {
			found[i] = foundStation{stationSummary: h.describeComplex(group.StopIDs[0], group.Name), Score: group.Score, MatchType: group.MatchType}
			found[i].Name = group.Name
		}

		result := findStationResult{
			SearchQuery:   stationQuery,
			StationsFound: len(found),
			Stations:      found,
			Timestamp:     h.env.NowMs(),
		}

		return h.createStandardResponse(result, fmt.Sprintf(`Found %d stations matching "%s"`, len(found), stationQuery), false)
	})
}

// nearestStationHint ends the messages about a name that no station matches.
const nearestStationHint = " For a cross street, address or landmark, use nearest_station with coordinates."

func noStationsMatching(query string) string {
	return `No stations found matching "` + query + `".` + nearestStationHint
}

// resolvedStation is one station complex, or the choices when the name fits several separate
// stations, or a message when it fits none.
type resolvedStation struct {
	kind      string // "station", "ambiguous" or "not_found"
	name      string
	parentIDs []string
	options   []stationSummary
	message   string
}

// resolveStation resolves a rider's station name (or a stop_id) to one station complex.
// Returns the choices instead when the name fits several separate stations.
// line is "" when the rider gave none.
func (h *Handlers) resolveStation(query, stopID, line string) resolvedStation {
	if stopID != "" {
		parent := h.parentStop(stopID)
		if parent == nil {
			return resolvedStation{kind: "not_found", message: `No station with stop_id "` + stopID + `"`}
		}
		return resolvedStation{kind: "station", name: parent.StopName, parentIDs: h.complexParents([]string{stopID})}
	}

	candidates := h.stationCandidates(query, line)
	if len(candidates) == 0 {
		return resolvedStation{kind: "not_found", message: noStationsMatching(query)}
	}
	if len(candidates) > 1 {
		options := make([]stationSummary, len(candidates))
		for i, c := range candidates {
			options[i] = h.describeComplex(c.StopIDs[0], c.Name)
		}
		return resolvedStation{kind: "ambiguous", options: options}
	}
	return resolvedStation{kind: "station", name: candidates[0].Name, parentIDs: h.complexParents(candidates[0].StopIDs)}
}

// parentStop is the station (location_type 1) with this stop ID, or nil.
func (h *Handlers) parentStop(stopID string) *stations.Stop {
	stops := h.stations.GetStopsData()
	for i := range stops {
		if stops[i].StopID == stopID && stops[i].LocationType == "1" {
			return &stops[i]
		}
	}
	return nil
}

// complexParents is every station ID in the complex these IDs belong to (the IDs themselves
// without the station list).
func (h *Handlers) complexParents(stopIDs []string) []string {
	complex := h.stations.GetComplexStations(stopIDs[0])
	if len(complex) == 0 {
		return stopIDs
	}
	ids := make([]string, len(complex))
	for i, s := range complex {
		ids[i] = s.StopID
	}
	return ids
}

// stationCandidates is the station complexes a rider's name could mean, best first. Empty when
// nothing matches. line is "" when the rider gave none.
func (h *Handlers) stationCandidates(query, line string) []stations.StationGroup {
	matches := h.stations.FindBestMatches(query)
	if len(matches) == 0 {
		return nil
	}

	// With a line, pick among the stations it serves, even if another station's name fits the
	// query better: "57 st" + N is 57 St-7 Av (not 57 St), "5 av" + E is 5 Av/53 St (not 5 Av)
	var onLine []stations.StationMatch
	if line != "" {
		for _, m := range matches {
			if slices.ContainsFunc(h.stations.GetComplexStations(m.StopID), func(s *stations.StationInfo) bool {
				return stations.StationServesLine(s, line)
			}) {
				onLine = append(onLine, m)
			}
		}
	}
	pool := matches
	if len(onLine) > 0 {
		pool = onLine
	}

	// Best-scoring matches, plus any major hub the name matched ("14th st" should also offer
	// 14 St-Union Sq, "42nd st" Grand Central-42 St), plus stations whose name starts with the
	// query's words ("57 st" also offers 57 St-7 Av, "23rd st" 23 St-Baruch College)
	prefix := stations.NormalizeStationName(query) + " "
	topScore := pool[0].Score
	var shortlist []stations.StationMatch
	for _, m := range pool {
		if m.Score == topScore || m.IsHub || strings.HasPrefix(stations.NormalizeStationName(m.StopName), prefix) {
			shortlist = append(shortlist, m)
		}
	}
	return h.stations.GroupByComplex(shortlist)
}

// destination is a station a rider's "to" could mean. Destinations are
// compared by identity (their pointers).
type destination struct {
	name      string
	parentIDs []string
}

// resolveDestinations is the stations a rider's destination could mean, or a message when there
// are none. Unlike the boarding station there is no "which 23 St?" question: next_trains keeps
// only the ones a train from the boarding station actually stops at.
func (h *Handlers) resolveDestinations(query, stopID string) (found []*destination, message string) {
	if stopID != "" {
		parent := h.parentStop(stopID)
		if parent == nil {
			return nil, `No station with stop_id "` + stopID + `"`
		}
		return []*destination{{name: parent.StopName, parentIDs: h.complexParents([]string{stopID})}}, ""
	}
	candidates := h.stationCandidates(query, "")
	if len(candidates) == 0 {
		return nil, noStationsMatching(query)
	}
	for _, c := range candidates {
		found = append(found, &destination{name: c.Name, parentIDs: h.complexParents(c.StopIDs)})
	}
	return found, ""
}

// trainPositionInfo says where the MTA last reported a train.
type trainPositionInfo struct {
	Status     string `json:"status"` // stopped_at, approaching, in_transit_to or departed
	Station    string `json:"station"`
	AsOf       string `json:"asOf"`
	SecondsAgo num    `json:"secondsAgo"`
}

// located is the result of trainPosition; stopsAway is nil when the count
// cannot be made.
type located struct {
	position  trainPositionInfo
	stopsAway *int
}

const positionClockSkewMs = 60 * 1000

// trainPosition is where the MTA last reported a train, and how many stops it still has to make
// to reach the rider's station (`calls[boardingIndex]`; `calls` are the station stops left on its
// trip). As the feeds behaved on 2026-11-30:
//   - Numbered lines and the L say stopped at / approaching / heading to the trip's next stop.
//   - The other lettered lines and the SIR only say which station the train last stopped at;
//     once it leaves, that station is no longer among the trip's stops: reported as "departed".
//   - On those lines, trips that have not left their terminal carry a placeholder (no status and
//     no stop sequence, timestamped with the scheduled departure): not a position.
//
// Returns nil when the report contradicts the prediction (a train already past the station).
// The error is nyctime.ErrInvalidTime for a report time that is not a valid date.
func (h *Handlers) trainPosition(vehicle *gtfsrt.VehiclePosition, calls []*gtfsrt.TripUpdate_StopTimeUpdate, boardingIndex int, now float64) (*located, error) {
	if vehicle == nil || str(vehicle.StopId) == "" || !h.stations.IsKnownStop(*vehicle.StopId) || boardingIndex < 0 {
		return nil, nil
	}
	// Without a timestamp the report cannot be placed in time
	if vehicle.Timestamp == nil {
		return nil, nil
	}
	reportedAt := float64(*vehicle.Timestamp) * 1000
	if reportedAt <= 0 || reportedAt-now > positionClockSkewMs {
		return nil, nil
	}
	// GTFS-realtime: a missing status means "in transit to", but only together with a stop sequence
	reported := gtfsrt.VehiclePosition_IN_TRANSIT_TO
	switch {
	case vehicle.CurrentStatus != nil:
		reported = *vehicle.CurrentStatus
	case vehicle.CurrentStopSequence == nil:
		return nil, nil
	}
	switch reported {
	case gtfsrt.VehiclePosition_STOPPED_AT, gtfsrt.VehiclePosition_INCOMING_AT, gtfsrt.VehiclePosition_IN_TRANSIT_TO:
	default:
		return nil, nil // a status number the schema does not know
	}

	at := slices.IndexFunc(calls, func(call *gtfsrt.TripUpdate_StopTimeUpdate) bool { return *call.StopId == *vehicle.StopId })
	if at > boardingIndex {
		return nil, nil
	}

	var status string
	var stopsAway *int
	count := func(n int) *int { return &n }
	if reported == gtfsrt.VehiclePosition_STOPPED_AT {
		if at == -1 {
			status, stopsAway = "departed", count(boardingIndex+1)
		} else {
			status, stopsAway = "stopped_at", count(boardingIndex-at)
		}
	} else {
		status = "in_transit_to"
		if reported == gtfsrt.VehiclePosition_INCOMING_AT {
			status = "approaching"
		}
		// Heading to a stop the trip no longer lists: the position stands, the count can't be made
		if at != -1 {
			stopsAway = count(boardingIndex - at + 1)
		}
	}
	asOf, err := nyctime.NycIsoNumber(reportedAt)
	if err != nil {
		return nil, err
	}
	return &located{
		position: trainPositionInfo{
			Status:     status,
			Station:    h.stationName(*vehicle.StopId),
			AsOf:       asOf,
			SecondsAgo: num(math.Max(0, compat.Round((now-reportedAt)/1000))),
		},
		stopsAway: stopsAway,
	}, nil
}

// stationName is the station's name in the station list, else in static GTFS.
func (h *Handlers) stationName(stopID string) string {
	if info := h.stations.GetStationInfo(stopID); info != nil {
		return info.Name
	}
	return h.stations.GetStopName(stopID)
}

// ambiguousResponse is the answer when a name fits several stations. extra
// keys follow the three standard ones.
func (h *Handlers) ambiguousResponse(query string, options []stationSummary, extra ...func(*compat.Object)) (Result, error) {
	data := compat.NewObject().Set("query", query).Set("ambiguous", true).Set("options", options)
	for _, add := range extra {
		add(data)
	}
	return h.createStandardResponse(data,
		fmt.Sprintf(`"%s" matches %d different stations. Ask the rider which one, then call again with its stop_id (or pass line).`, query, len(options)),
		false)
}

// arrivalTo is the `to` of an arrival: the destination station the train reaches.
type arrivalTo struct {
	Station string `json:"station"`
	StopID  string `json:"stopId"`
	Stops   int    `json:"stops"`
	// The three below are set together, when the feed has a time for the stop.
	ArrivalTime *string `json:"arrivalTime,omitzero"`
	MinutesAway *num    `json:"minutesAway,omitzero"`
	RideMinutes *num    `json:"rideMinutes,omitzero"`
}

// arrival is one train in the next_trains answer.
type arrival struct {
	Line               string             `json:"line"`
	Express            bool               `json:"express,omitzero"`
	RouteID            *string            `json:"routeId,omitzero"`
	Direction          *string            `json:"direction"`
	Destination        string             `json:"destination"`
	DestinationBorough *string            `json:"destinationBorough"`
	ArrivalTime        string             `json:"arrivalTime"`
	MinutesAway        num                `json:"minutesAway"`
	ArrivalTimestamp   num                `json:"arrivalTimestamp"`
	Station            string             `json:"station"`
	StopID             string             `json:"stopId"`
	TripID             *string            `json:"tripId,omitzero"`
	Confirmed          bool               `json:"confirmed"`
	Position           *trainPositionInfo `json:"position,omitzero"`
	StopsAway          *int               `json:"stopsAway,omitzero"`
	To                 *arrivalTo         `json:"to,omitzero"`

	// reach is which destination station the train reaches and when. nil
	// without "to".
	reach *reached
}

// reached is a destination and the time the train gets there in Unix
// milliseconds; at is nil when the feed has no prediction.
type reached struct {
	destination *destination
	at          *float64
}

type toStations struct {
	Query    string           `json:"query"`
	Stations []stationSummary `json:"stations"`
}

type nextTrainsResult struct {
	Station             string      `json:"station"`
	StopIDs             []string    `json:"stopIds"`
	Lines               []string    `json:"lines"`
	AvailableDirections []string    `json:"availableDirections"`
	Arrivals            []*arrival  `json:"arrivals"`
	Count               int         `json:"count"`
	To                  *toStations `json:"to,omitzero"`
	UnavailableFeeds    []string    `json:"unavailableFeeds,omitzero"`
	StaleFeeds          []string    `json:"staleFeeds,omitzero"`
	DelayedFeeds        []string    `json:"delayedFeeds,omitzero"`
	Note                string      `json:"note,omitzero"`
}

func (h *Handlers) handleNextTrains(ctx context.Context, a arguments) (Result, error) {
	stationArg, err := a.stringArg("station")
	if err != nil {
		return Result{}, err
	}
	stopIDInput, err := a.stringArg("stop_id")
	if err != nil {
		return Result{}, err
	}
	directionArg, err := a.stringArg("direction")
	if err != nil {
		return Result{}, err
	}
	limitArg, err := a.numberArg("limit")
	if err != nil {
		return Result{}, err
	}
	lineArg, err := a.stringArg("line")
	if err != nil {
		return Result{}, err
	}
	toArg, err := a.stringArg("to")
	if err != nil {
		return Result{}, err
	}
	toStopIDArg, err := a.stringArg("to_stop_id")
	if err != nil {
		return Result{}, err
	}
	if err := h.loadStaticData(ctx); err != nil {
		return Result{}, err
	}

	stationQuery := stationArg.trimmed()
	stopIDRaw := stations.ToUpperCase(stopIDInput.trimmed())
	stopIDArg := trimPlatformSuffix(stopIDRaw)
	// A platform ID ("635N") means that platform's trains only; station IDs never end in N/S
	platform := ""
	if stopIDRaw != stopIDArg {
		platform = stopIDRaw
	}
	if stationQuery == "" && stopIDArg == "" {
		return h.errorResponse(nil, "Please provide a station name or stop_id.")
	}
	toQuery := toArg.trimmed()
	toStopID := trimPlatformSuffix(stations.ToUpperCase(toStopIDArg.trimmed()))
	// "" when the rider gave no line
	line := lineArg.orEmpty()

	return h.attempt("next_trains", "Train arrival data temporarily unavailable.", func() (Result, error) {
		if message, unknown := h.unknownLine(line); unknown {
			return h.errorResponse(queryData{line}, message)
		}
		resolved := h.resolveStation(stationQuery, stopIDArg, line)
		if resolved.kind == "not_found" {
			query := stopIDArg
			if query == "" {
				query = stationQuery
			}
			return h.errorResponse(queryData{query}, resolved.message)
		}
		if resolved.kind == "ambiguous" {
			return h.ambiguousResponse(stationQuery, resolved.options, func(data *compat.Object) {
				data.Set("arrivals", []*arrival{}).Set("count", 0)
			})
		}
		stationName, parentIDs := resolved.name, resolved.parentIDs

		parentIDSet := map[string]bool{}
		for _, id := range parentIDs {
			parentIDSet[id] = true
		}

		// "to": keep only trains that also stop at the rider's destination (no transfers)
		toLabel := toStopID
		if toLabel == "" {
			toLabel = toQuery
		}
		var destinations []*destination // nil: the rider gave no destination
		if toLabel != "" {
			found, message := h.resolveDestinations(toQuery, toStopID)
			if message != "" {
				return h.errorResponse(queryData{toLabel}, "Destination not found. "+message)
			}
			destinations = []*destination{}
			for _, d := range found {
				if !slices.ContainsFunc(d.parentIDs, func(id string) bool { return parentIDSet[id] }) {
					destinations = append(destinations, d)
				}
			}
			if len(destinations) == 0 {
				return h.errorResponse(queryData{toLabel},
					fmt.Sprintf(`The destination "%s" is %s, the station the rider is leaving from.`, toLabel, stationName))
			}
		}
		// As the rider said it; a stop ID is shown as its station's name
		toName := `"` + toQuery + `"`
		if toStopID != "" && destinations != nil {
			toName = destinations[0].name
		}
		destinationOf := map[string]*destination{}
		for _, d := range destinations {
			for _, id := range d.parentIDs {
				destinationOf[id] = d
			}
		}

		data, err := h.feeds.FetchMTAData(ctx, false)
		if err != nil {
			return Result{}, err
		}
		arrivals := []*arrival{}
		now := float64(h.env.NowMs())
		const pastGraceMs = 30 * 1000
		// Trains that could be boarded here, before the destination filter
		boardable := 0

		vehicles := map[string]*gtfsrt.VehiclePosition{}
		for _, entity := range data.Entity {
			if entity.Vehicle == nil || entity.Vehicle.Trip == nil {
				continue
			}
			if tripID := str(entity.Vehicle.Trip.TripId); tripID != "" && !entity.GetIsDeleted() {
				vehicles[tripID] = entity.Vehicle
			}
		}

		for _, entity := range data.Entity {
			if entity.GetIsDeleted() || entity.TripUpdate == nil {
				continue
			}
			trip := entity.TripUpdate.Trip
			if trip == nil || canceledOrDeleted(trip) {
				continue
			}
			if line != "" && !stations.RouteMatchesLine(trip.GetRouteId(), line) {
				continue
			}

			updates := entity.TripUpdate.StopTimeUpdate
			// Where riders get off: the last update that is a station (see IsKnownStop)
			var servedStops []*gtfsrt.TripUpdate_StopTimeUpdate
			for _, u := range updates {
				if !skipped(u) {
					servedStops = append(servedStops, u)
				}
			}
			var terminal *gtfsrt.TripUpdate_StopTimeUpdate
			for i := len(servedStops) - 1; i >= 0; i-- {
				if u := servedStops[i]; u.StopId != nil && h.stations.IsKnownStop(*u.StopId) {
					terminal = u
					break
				}
			}
			if terminal == nil && len(servedStops) > 0 {
				terminal = servedStops[len(servedStops)-1]
			}
			var terminalInfo *stations.StationInfo
			if terminal != nil && str(terminal.StopId) != "" {
				terminalInfo = h.stations.GetStationInfo(*terminal.StopId)
			}
			// The station stops the train still makes, in order
			var calls []*gtfsrt.TripUpdate_StopTimeUpdate
			for _, u := range servedStops {
				if str(u.StopId) != "" && h.stations.IsKnownStop(*u.StopId) {
					calls = append(calls, u)
				}
			}
			// NYCT extension: true = a real train has been dispatched on this trip;
			// false = a schedule placeholder that may not run as shown
			confirmed := false
			if nyct, ok := proto.GetExtension(trip, gtfsrt.E_NyctTripDescriptor).(*gtfsrt.NyctTripDescriptor); ok && nyct != nil {
				confirmed = nyct.GetIsAssigned()
			}

			for _, update := range updates {
				if str(update.StopId) == "" || skipped(update) || noData(update) {
					continue
				}
				stopID := *update.StopId
				if platform != "" && stopID != platform {
					continue
				}
				base := trimPlatformSuffix(stopID)
				if !parentIDSet[base] {
					continue
				}
				// The train ends its run here — nothing to board
				if update == terminal {
					continue
				}

				arrivalTimestamp, ok := eventTime(update)
				if !ok {
					continue
				}
				if arrivalTimestamp < now-pastGraceMs {
					continue
				}
				boardable++

				boardingIndex := slices.Index(calls, update)
				var to *arrivalTo
				var reach *reached
				if destinations != nil {
					var later []*gtfsrt.TripUpdate_StopTimeUpdate
					if boardingIndex >= 0 {
						later = calls[boardingIndex+1:]
					}
					hops := slices.IndexFunc(later, func(call *gtfsrt.TripUpdate_StopTimeUpdate) bool {
						return destinationOf[trimPlatformSuffix(*call.StopId)] != nil
					})
					if hops == -1 {
						continue
					}
					stop := later[hops]
					reach = &reached{destination: destinationOf[trimPlatformSuffix(*stop.StopId)]}
					to = &arrivalTo{Station: h.stationName(*stop.StopId), StopID: *stop.StopId, Stops: hops + 1}
					if reachTime, ok := eventTime(stop); ok && reachTime >= arrivalTimestamp {
						at := reachTime
						reach.at = &at
						iso, err := nyctime.NycIsoNumber(at)
						if err != nil {
							return Result{}, err
						}
						minutesAway := num(math.Max(0, compat.Round((at-now)/60000)))
						rideMinutes := num(compat.Round((at - arrivalTimestamp) / 60000))
						to.ArrivalTime, to.MinutesAway, to.RideMinutes = &iso, &minutesAway, &rideMinutes
					}
				}
				// Only dispatched trains have a position; placeholders have nothing to locate
				var where *located
				if confirmed {
					var vehicle *gtfsrt.VehiclePosition
					if tripID := str(trip.TripId); tripID != "" {
						vehicle = vehicles[tripID]
					}
					if where, err = h.trainPosition(vehicle, calls, boardingIndex, now); err != nil {
						return Result{}, err
					}
				}

				// Line as riders know it ("S", "SIR", "6"); the feed's route ID only when it differs
				if trip.RouteId == nil {
					return Result{}, errors.New("Cannot read properties of undefined (reading 'trim')")
				}
				riderLine, express := stations.RiderLine(*trip.RouteId)
				arrivalTime, err := nyctime.NycIsoNumber(arrivalTimestamp)
				if err != nil {
					return Result{}, err
				}
				train := &arrival{
					Line:             riderLine,
					Express:          express,
					Destination:      "Unknown destination",
					ArrivalTime:      arrivalTime,
					MinutesAway:      num(math.Max(0, compat.Round((arrivalTimestamp-now)/60000))),
					ArrivalTimestamp: num(arrivalTimestamp),
					Station:          stationName,
					StopID:           stopID,
					TripID:           trip.TripId,
					Confirmed:        confirmed,
					To:               to,
					reach:            reach,
				}
				if riderLine != *trip.RouteId {
					train.RouteID = trip.RouteId
				}
				if label, ok := h.stations.DirectionLabel(stopID); ok {
					train.Direction = &label
				}
				if terminal != nil && str(terminal.StopId) != "" {
					train.Destination = h.stations.GetStopName(*terminal.StopId)
				}
				if terminalInfo != nil {
					// An unknown code leaves the borough null
					if borough, ok := boroughs[terminalInfo.Borough]; ok {
						train.DestinationBorough = &borough
					}
				}
				if info := h.stations.GetStationInfo(base); info != nil {
					train.Station = info.Name
				}
				if where != nil {
					train.Position, train.StopsAway = &where.position, where.stopsAway
				}
				arrivals = append(arrivals, train)
			}
		}
		slices.SortStableFunc(arrivals, func(a, b *arrival) int {
			return sign(float64(a.ArrivalTimestamp) - float64(b.ArrivalTimestamp))
		})

		// Direction: the MTA platform label ("Uptown", "Manhattan"), the train's destination
		// ("coney island") or its borough ("bronx"). If nothing matches, show every direction.
		var labelsSeen []string
		for _, a := range arrivals {
			if a.Direction != nil && *a.Direction != "" {
				labelsSeen = append(labelsSeen, *a.Direction)
			}
		}
		if len(labelsSeen) == 0 {
			for _, id := range parentIDs {
				for _, suffix := range []string{"N", "S"} {
					if label, ok := h.stations.DirectionLabel(id + suffix); ok && label != "" {
						labelsSeen = append(labelsSeen, label)
					}
				}
			}
		}
		availableDirections := nonNil(compat.Unique(labelsSeen))

		var notes []string
		shown := arrivals
		direction := ""
		if directionArg.is == given {
			direction = compat.Trim(directionArg.value)
		}
		wanted := stations.NormalizeDirection(direction)
		if wanted != "" {
			// "N"/"south" pick the platform direction only; as text, "n" would match nearly every destination
			byName := stations.CompassDirection(direction) == ""
			startsWord := func(text string) bool {
				return strings.Contains(" "+stations.ToLowerCase(text), " "+wanted)
			}
			matching := []*arrival{}
			for _, a := range arrivals {
				if h.stations.DirectionMatches(a.StopID, direction) ||
					(byName && (startsWord(a.Destination) || startsWord(str(a.DestinationBorough)))) {
					matching = append(matching, a)
				}
			}
			if len(matching) > 0 || !byName {
				shown = matching
				if len(matching) == 0 {
					notes = append(notes, fmt.Sprintf(`No upcoming trains match "%s" at this station right now.`, direction))
				}
			} else if len(arrivals) > 0 {
				notes = append(notes, fmt.Sprintf(`No upcoming trains match "%s" (directions here: %s); showing all directions.`,
					direction, strings.Join(availableDirections, ", ")))
			}
		}

		if line != "" && len(arrivals) == 0 {
			complex := h.stations.GetComplexStations(parentIDs[0])
			if len(complex) > 0 && !slices.ContainsFunc(complex, func(s *stations.StationInfo) bool { return stations.StationServesLine(s, line) }) {
				notes = append(notes, fmt.Sprintf("The %s isn't a daytime line at %s (daytime lines: %s); night and weekend service can differ.",
					stations.ToUpperCase(line), stationName, strings.Join(h.stations.GetComplexRoutes(parentIDs[0]), " ")))
			}
		}
		lineLabel := ""
		if line != "" {
			lineLabel = stations.ToUpperCase(line) + " "
		}
		if len(arrivals) == 0 && destinations != nil && boardable > 0 {
			notes = append(notes, fmt.Sprintf("None of the upcoming %strains the MTA reports at %s also stops at %s (stations considered: to.stations). The trip may need a transfer (station_transfers lists the connecting lines), or that service may not be running now.",
				lineLabel, stationName, toName))
		} else if len(arrivals) == 0 {
			notes = append(notes, fmt.Sprintf("No upcoming %strains are currently reported by the MTA for this station. Check service alerts (service_disruptions).", lineLabel))
		}

		limit := clampLimit(limitArg, 10)
		listed := shown[:min(limit, len(shown))]
		result := nextTrainsResult{
			Station:             stationName,
			StopIDs:             parentIDs,
			Lines:               h.stations.GetComplexRoutes(parentIDs[0]),
			AvailableDirections: availableDirections,
			Arrivals:            listed,
			Count:               len(listed),
		}
		if destinations != nil {
			// The destination stations the listed trains reach; with no trains, every station the name fits
			var reachedStations []*destination
			for _, a := range listed {
				if !slices.Contains(reachedStations, a.reach.destination) {
					reachedStations = append(reachedStations, a.reach.destination)
				}
			}
			described := reachedStations
			if len(described) == 0 {
				described = destinations
			}
			result.To = &toStations{Query: toLabel, Stations: make([]stationSummary, len(described))}
			for i, d := range described {
				result.To.Stations[i] = h.describeComplex(d.parentIDs[0], d.name)
			}
			if len(reachedStations) > 1 {
				notes = append(notes, fmt.Sprintf("%s fits %d different stations these trains stop at (to.stations); each arrival's to.station and to.stopId say which one it reaches. If the rider means one of them, call again with its stop ID as to_stop_id.",
					toName, len(reachedStations)))
			}
			// A local that leaves first can arrive after the express behind it
			if len(listed) > 0 {
				first := listed[0]
				var timed []*arrival
				for _, a := range listed {
					if a.reach.destination == first.reach.destination && a.reach.at != nil {
						timed = append(timed, a)
					}
				}
				slices.SortStableFunc(timed, func(a, b *arrival) int { return sign(*a.reach.at - *b.reach.at) })
				if len(timed) > 0 {
					quickest := timed[0]
					if quickest != first && first.reach.at != nil && *first.reach.at-*quickest.reach.at >= 60000 {
						name := quickest.Line
						if quickest.Express {
							name += " express"
						}
						notes = append(notes, fmt.Sprintf("The first train to leave is not the first to arrive: the %s leaving in %s min reaches %s in %s min, the first train listed in %s min.",
							name, quickest.MinutesAway, quickest.To.Station, *quickest.To.MinutesAway, *first.To.MinutesAway))
					}
				}
			}
		}
		if len(data.FeedStatus.FailedFeeds) > 0 {
			result.UnavailableFeeds = data.FeedStatus.FailedFeeds
		}
		if len(data.FeedStatus.StaleFeeds) > 0 {
			result.StaleFeeds = data.FeedStatus.StaleFeeds
			notes = append(notes, fmt.Sprintf("Some MTA feeds are unavailable; cached predictions up to five minutes old are included (%s).",
				strings.Join(data.FeedStatus.StaleFeeds, ", ")))
		}
		if delayed := data.DelayedFeeds(float64(h.env.NowMs())); len(delayed) > 0 {
			result.DelayedFeeds = delayed
			notes = append(notes, delayedNote(delayed))
		}
		if len(notes) > 0 {
			result.Note = strings.Join(notes, " ")
		}

		message := fmt.Sprintf("Found %d upcoming trains for %s", result.Count, stationName)
		if destinations != nil {
			message = fmt.Sprintf("Found %d upcoming trains from %s that also stop at %s", result.Count, stationName, toName)
		}
		return h.createStandardResponse(result, message, false)
	})
}

// delayedNote tells the rider that the MTA's own data is behind.
func delayedNote(feeds []string) string {
	return fmt.Sprintf("Some MTA data is more than a minute old, so times may not be real time (%s).", strings.Join(feeds, ", "))
}

// sign turns a difference (a - b) into the int Go's sort functions want. NaN
// counts as 0, that is, as equal.
func sign(d float64) int {
	switch {
	case d < 0:
		return -1
	case d > 0:
		return 1
	}
	return 0
}

// nonNil returns an empty list for a nil one, so that it is written as [].
func nonNil[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

// topAlert is one of the three alerts service_status shows.
type topAlert struct {
	Header        string   `json:"header"`
	Severity      string   `json:"severity"`
	AlertType     any      `json:"alertType"`
	AffectedLines []string `json:"affectedLines"`
}

func (h *Handlers) handleServiceStatus(ctx context.Context, a arguments) (Result, error) {
	lineArg, err := a.stringArg("line")
	if err != nil {
		return Result{}, err
	}

	return h.attempt("service_status", "Service status temporarily unavailable.", func() (Result, error) {
		if a.null {
			return Result{}, errors.New("Cannot read properties of null (reading 'line')")
		}
		if message, unknown := h.unknownLine(lineArg.orEmpty()); unknown {
			return h.errorResponse(queryData{lineArg.value}, message)
		}
		// "" when the rider gave no line
		line := ""
		if lineArg.is == given {
			line = stations.ToUpperCase(compat.Trim(lineArg.value))
		}
		data, activeAlerts, err := both(
			func() (*feeds.Data, error) { return h.feeds.FetchMTAData(ctx, false) },
			func() ([]*alerts.SubwayAlert, error) {
				return h.alerts.GetSubwayAlerts(ctx, alerts.AlertFilters{Line: line, ActiveOnly: true})
			},
		)
		if err != nil {
			return Result{}, err
		}

		trips := 0
		for _, entity := range data.Entity {
			if trip := liveTrip(entity); trip != nil && (line == "" || stations.RouteMatchesLine(trip.GetRouteId(), line)) {
				trips++
			}
		}

		topAlerts := make([]topAlert, min(3, len(activeAlerts)))
		for i := range topAlerts {
			alert := activeAlerts[i]
			lines, err := alert.RiderLines()
			if err != nil {
				return Result{}, err
			}
			topAlerts[i] = topAlert{Header: alert.Header, Severity: alert.Severity, AlertType: alert.AlertType, AffectedLines: lines}
		}
		result := compat.NewObject()
		if line != "" {
			result.Set("line", line)
		} else {
			result.Set("line", nil)
		}
		result.
			Set("activeTrips", trips).
			Set("activeAlerts", len(activeAlerts)).
			Set("topAlerts", topAlerts).
			Set("unavailableFeeds", nonNil(data.FeedStatus.FailedFeeds)).
			Set("staleFeeds", nonNil(data.FeedStatus.StaleFeeds))

		// Also in data.note (like next_trains): clients that read only data still see them
		var notes []string
		if delayed := data.DelayedFeeds(float64(h.env.NowMs())); len(delayed) > 0 {
			result.Set("delayedFeeds", delayed)
			notes = append(notes, delayedNote(delayed))
		}
		if len(activeAlerts) > 3 {
			notes = append(notes, fmt.Sprintf("Showing the 3 most severe of %d alerts; subway_alerts lists them all.", len(activeAlerts)))
		}
		if line != "" {
			if running, known := liveTripsOnLine(data, line); known && running == 0 {
				if err := h.stations.EnsureDataLoaded(ctx); err != nil {
					return Result{}, err
				}
				pattern, hasPattern := h.servicePattern(line)
				hint := ""
				if hasPattern && pattern != "" {
					result.Set("servicePattern", pattern)
					hint = "; servicePattern says when the line normally runs"
				} else {
					result.Set("servicePattern", nil)
				}
				notes = append(notes, fmt.Sprintf("No %s trains are currently reported by the MTA%s.", lineName(line), hint))
			}
		}
		if len(notes) > 0 {
			result.Set("note", strings.Join(notes, " "))
		}
		message := "Service status for the system"
		if line != "" {
			message = "Service status for the " + line + " line"
		}
		if len(notes) > 0 {
			message += ": " + strings.Join(notes, " ")
		}
		return h.createStandardResponse(result, message, false)
	})
}

// alertPeriod is the activePeriod of an alert in the subway_alerts answer.
type alertPeriod struct {
	Start *string `json:"start"`
	End   *string `json:"end"`
}

// alertInfo is one alert in the subway_alerts answer.
type alertInfo struct {
	Header        string       `json:"header"`
	Description   *string      `json:"description"`
	AlertType     any          `json:"alertType"`
	Severity      string       `json:"severity"`
	Category      string       `json:"category"`
	AffectedLines []string     `json:"affectedLines"`
	IsActive      bool         `json:"isActive"`
	ActivePeriod  *alertPeriod `json:"activePeriod"`
	UpdatedAt     *string      `json:"updatedAt"`
}

type subwayAlertsResult struct {
	Total    int         `json:"total"`
	Returned int         `json:"returned"`
	Alerts   []alertInfo `json:"alerts"`
}

// isoOrNull is a time in Unix milliseconds in ISO form, or nil when it is missing, 0 or NaN.
func isoOrNull(ms *float64) (*string, error) {
	if ms == nil || *ms == 0 || math.IsNaN(*ms) {
		return nil, nil
	}
	iso, err := nyctime.NycIsoNumber(*ms)
	if err != nil {
		return nil, err
	}
	return &iso, nil
}

func (h *Handlers) handleSubwayAlerts(ctx context.Context, a arguments) (Result, error) {
	lineArg, err := a.stringArg("line")
	if err != nil {
		return Result{}, err
	}
	activeOnlyArg, err := a.boolArg("active_only")
	if err != nil {
		return Result{}, err
	}
	categoryArg, err := a.stringArg("category")
	if err != nil {
		return Result{}, err
	}
	severityArg, err := a.stringArg("severity")
	if err != nil {
		return Result{}, err
	}

	return h.attempt("subway_alerts", "Subway alerts temporarily unavailable.", func() (Result, error) {
		if a.null {
			return Result{}, errors.New("Cannot read properties of null (reading 'line')")
		}
		if message, unknown := h.unknownLine(lineArg.orEmpty()); unknown {
			return h.errorResponse(queryData{lineArg.value}, message)
		}
		found, err := h.alerts.GetSubwayAlerts(ctx, alerts.AlertFilters{
			Line:       lineArg.orEmpty(),
			ActiveOnly: activeOnlyArg.is != given || activeOnlyArg.value, // active alerts only, unless false is given
			Severity:   severityArg.orEmpty(),
			Category:   categoryArg.orEmpty(),
		})
		if err != nil {
			return Result{}, err
		}

		const maxAlerts = 15
		result := subwayAlertsResult{
			Total:    len(found),
			Returned: min(len(found), maxAlerts),
			Alerts:   make([]alertInfo, min(len(found), maxAlerts)),
		}
		for i := range result.Alerts {
			alert := found[i]
			lines, err := alert.RiderLines()
			if err != nil {
				return Result{}, err
			}
			info := alertInfo{
				Header:        alert.Header,
				Description:   alert.Description,
				AlertType:     alert.AlertType,
				Severity:      alert.Severity,
				Category:      alert.Category,
				AffectedLines: lines,
				IsActive:      alert.IsActive,
			}
			if period := alert.ActivePeriod; period != nil {
				info.ActivePeriod = &alertPeriod{}
				if info.ActivePeriod.Start, err = isoOrNull(&period.Start); err != nil {
					return Result{}, err
				}
				if info.ActivePeriod.End, err = isoOrNull(period.End); err != nil {
					return Result{}, err
				}
			}
			if info.UpdatedAt, err = isoOrNull(alert.UpdatedAt); err != nil {
				return Result{}, err
			}
			result.Alerts[i] = info
		}

		subject := "system"
		if lineArg.truthy() {
			subject = lineArg.value
		}
		message := fmt.Sprintf("Found %d alerts for %s", result.Total, subject)
		if result.Total > result.Returned {
			message += fmt.Sprintf(" (showing %d most severe)", result.Returned)
		}
		return h.createStandardResponse(result, message, false)
	})
}

// connection is one station of the station_transfers answer.
type connection struct {
	Name   string   `json:"name"`
	StopID string   `json:"stopId"`
	Lines  []string `json:"lines"`
}

type stationTransfersResult struct {
	Station     string       `json:"station"`
	Lines       []string     `json:"lines"`
	Connections []connection `json:"connections"`
}

func (h *Handlers) handleStationTransfers(ctx context.Context, a arguments) (Result, error) {
	stationArg, err := a.stringArg("station")
	if err != nil {
		return Result{}, err
	}
	stopIDArg, err := a.stringArg("stop_id")
	if err != nil {
		return Result{}, err
	}
	lineArg, err := a.stringArg("line")
	if err != nil {
		return Result{}, err
	}
	if err := h.loadStaticData(ctx); err != nil {
		return Result{}, err
	}
	stationQuery := stationArg.trimmed()
	stopID := trimPlatformSuffix(stations.ToUpperCase(stopIDArg.trimmed()))
	if stationQuery == "" && stopID == "" {
		return h.errorResponse(nil, "Please provide a station name or stop_id.")
	}

	return h.attempt("station_transfers", "Transfer information temporarily unavailable.", func() (Result, error) {
		if message, unknown := h.unknownLine(lineArg.orEmpty()); unknown {
			return h.errorResponse(queryData{lineArg.value}, message)
		}
		resolved := h.resolveStation(stationQuery, stopID, lineArg.orEmpty())
		if resolved.kind == "not_found" {
			return h.errorResponse(queryData{stationQuery}, resolved.message)
		}
		if resolved.kind == "ambiguous" {
			return h.ambiguousResponse(stationQuery, resolved.options)
		}

		// Everything in the complex, plus any transfers.txt partners outside it
		connectedIDs := compat.NewOSet(resolved.parentIDs...)
		for _, t := range h.stations.GetTransfersData() {
			if connectedIDs.Has(t.FromStopID) {
				connectedIDs.Add(t.ToStopID)
			}
			if connectedIDs.Has(t.ToStopID) {
				connectedIDs.Add(t.FromStopID)
			}
		}

		connections := []connection{}
		var allLines []string
		for _, id := range connectedIDs.Values() {
			c := connection{Name: h.stations.GetStopName(id), StopID: id, Lines: []string{}}
			if info := h.stations.GetStationInfo(id); info != nil {
				c.Name, c.Lines = info.Name, nonNil(info.Routes)
			}
			connections = append(connections, c)
			allLines = append(allLines, c.Lines...)
		}

		result := stationTransfersResult{
			Station:     resolved.name,
			Lines:       stations.SortRoutes(compat.Unique(allLines)),
			Connections: connections,
		}

		return h.createStandardResponse(result,
			fmt.Sprintf("%s: %d lines across %d connected platforms", resolved.name, len(result.Lines), len(connections)), false)
	})
}

// coordinates is a position in the nearest_station answer.
type coordinates struct {
	Lat num `json:"lat"`
	Lon num `json:"lon"`
}

// nearbyStation is one station of the nearest_station answer.
type nearbyStation struct {
	Name               string      `json:"name"`
	StopIDs            []string    `json:"stopIds"`
	Lines              []string    `json:"lines"`
	Borough            *string     `json:"borough"`
	Accessibility      *string     `json:"accessibility"`
	AccessibilityNotes *string     `json:"accessibilityNotes"`
	StopID             string      `json:"stopId"`
	Distance           num         `json:"distance"`
	Coordinates        coordinates `json:"coordinates"`
}

// nearestCandidate is the closest platform of one complex.
type nearestCandidate struct {
	stopID   string
	stopName string
	distance float64
	lat, lon float64
}

func (h *Handlers) handleNearestStation(ctx context.Context, a arguments) (Result, error) {
	latArg, err := a.numberArg("lat")
	if err != nil {
		return Result{}, err
	}
	lonArg, err := a.numberArg("lon")
	if err != nil {
		return Result{}, err
	}
	limitArg, err := a.numberArg("limit")
	if err != nil {
		return Result{}, err
	}
	radiusArg, err := a.numberArg("radius")
	if err != nil {
		return Result{}, err
	}
	accessibleOnlyArg, err := a.boolArg("accessible_only")
	if err != nil {
		return Result{}, err
	}
	serviceFilterArg, err := a.stringListArg("service_filter")
	if err != nil {
		return Result{}, err
	}
	if err := h.loadStaticData(ctx); err != nil {
		return Result{}, err
	}
	if latArg.is == missing || lonArg.is == missing {
		return h.errorResponse(nil, "GPS coordinates (lat/lon) are required.")
	}
	// A coordinate that is null is not valid either
	if latArg.is != given || lonArg.is != given || math.Abs(latArg.value) > 90 || math.Abs(lonArg.value) > 180 {
		return h.errorResponse(nil, "Please provide valid GPS coordinates: latitude -90 to 90, longitude -180 to 180.")
	}

	return h.attempt("nearest_station", "Nearest station search temporarily unavailable.", func() (Result, error) {
		stopsData := h.stations.GetStopsData()
		radius := 1000.0
		if radiusArg.is == given && radiusArg.value > 0 {
			radius = radiusArg.value
		}
		limit := clampLimit(limitArg, 20)
		accessibleOnly := accessibleOnlyArg.truthy()

		// Nearest platform per complex, so Union Sq shows up once, not three times
		byComplex := compat.NewOMap[string, nearestCandidate]()
		for i := range stopsData {
			stop := &stopsData[i]
			if stop.LocationType != "1" || stop.StopLat == "" || stop.StopLon == "" {
				continue
			}
			lat, lon := stations.ToNumber(stop.StopLat), stations.ToNumber(stop.StopLon)
			distance := compat.Round(stations.CalculateDistance(latArg.value, lonArg.value, lat, lon))

			key, ok := h.stations.ComplexOf(stop.StopID)
			if !ok {
				key = stop.StopID
			}
			existing, found := byComplex.Get(key)
			if !found || distance < existing.distance {
				byComplex.Set(key, nearestCandidate{stopID: stop.StopID, stopName: stop.StopName, distance: distance, lat: lat, lon: lon})
			}
		}

		candidates := byComplex.Values()
		slices.SortStableFunc(candidates, func(a, b nearestCandidate) int { return sign(a.distance - b.distance) })
		if accessibleOnly {
			candidates = slices.DeleteFunc(candidates, func(s nearestCandidate) bool {
				accessibility, _ := complexAccessibility(h.stations.GetComplexStations(s.stopID))
				return accessibility != stations.AccessibilityFull && accessibility != stations.AccessibilityPartial
			})
		}
		if len(serviceFilterArg.values) > 0 {
			for _, line := range serviceFilterArg.values {
				if message, unknown := h.unknownLine(line); unknown {
					return h.errorResponse(queryData{line}, message)
				}
			}
			candidates = slices.DeleteFunc(candidates, func(s nearestCandidate) bool {
				complex := h.stations.GetComplexStations(s.stopID)
				return !slices.ContainsFunc(serviceFilterArg.values, func(line string) bool {
					return slices.ContainsFunc(complex, func(st *stations.StationInfo) bool {
						return stations.StationServesLine(st, line) && (!accessibleOnly || st.Accessibility != stations.AccessibilityNone)
					})
				})
			})
		}

		nearby := []nearbyStation{}
		for _, s := range candidates {
			if len(nearby) == limit {
				break
			}
			if !(s.distance <= radius) {
				continue
			}
			summary := h.describeComplex(s.stopID, s.stopName)
			nearby = append(nearby, nearbyStation{
				Name:               summary.Name,
				StopIDs:            summary.StopIDs,
				Lines:              summary.Lines,
				Borough:            summary.Borough,
				Accessibility:      summary.Accessibility,
				AccessibilityNotes: summary.AccessibilityNotes,
				StopID:             s.stopID,
				Distance:           num(s.distance),
				Coordinates:        coordinates{Lat: num(s.lat), Lon: num(s.lon)},
			})
		}

		// Nothing in range: say how far the closest (matching) station is, or that the coordinates are off
		hint := ""
		if len(nearby) == 0 && len(candidates) > 0 {
			closest := candidates[0]
			name := closest.stopName
			if info := h.stations.GetStationInfo(closest.stopID); info != nil {
				name = info.Name
			}
			if closest.distance > 50000 {
				hint = fmt.Sprintf(". The closest station is %s km away — check the coordinates (New York City is around lat 40.7, lon -74.0)",
					num(compat.Round(closest.distance/1000)))
			} else {
				hint = fmt.Sprintf(". The closest is %s (stopId %s), %sm away", name, closest.stopID, num(closest.distance))
			}
		}
		return h.createStandardResponse(nearby, fmt.Sprintf("Found %d stations within %sm%s", len(nearby), num(radius), hint), false)
	})
}

// listedEquipment is the elevators and escalators the MTA lists at one station.
type listedEquipment struct {
	station, lines        feeds.Value
	elevators, escalators int
}

func (h *Handlers) handleElevatorEscalatorStatus(ctx context.Context, a arguments) (Result, error) {
	stationArg, err := a.stringArg("station")
	if err != nil {
		return Result{}, err
	}
	equipmentTypeArg, err := a.stringArg("equipment_type")
	if err != nil {
		return Result{}, err
	}
	adaOnlyArg, err := a.boolArg("ada_only")
	if err != nil {
		return Result{}, err
	}
	outageTypeArg, err := a.stringArg("outage_type")
	if err != nil {
		return Result{}, err
	}

	return h.attempt("elevator_and_escalator_status", "Elevator and escalator status temporarily unavailable.", func() (Result, error) {
		allOutages, equipmentList, err := both(
			func() ([]feeds.EquipmentOutage, error) { return h.feeds.FetchEquipmentOutages(ctx) },
			func() ([]feeds.Equipment, error) { return h.feeds.FetchEquipmentList(ctx) },
		)
		if err != nil {
			return Result{}, err
		}
		// A later row replaces an earlier one with the same number. A number that is a
		// JSON object or array is never found.
		equipmentByID := map[feeds.Value]*feeds.Equipment{}
		for i := range equipmentList {
			if key := equipmentList[i].EquipmentNo; isPrimitive(key) {
				equipmentByID[key] = &equipmentList[i]
			}
		}
		if a.null {
			return Result{}, errors.New("Cannot read properties of null (reading 'outage_type')")
		}
		filtered := allOutages
		keep := func(test func(item *feeds.EquipmentOutage) bool) {
			kept := make([]feeds.EquipmentOutage, 0, len(filtered))
			for i := range filtered {
				if test(&filtered[i]) {
					kept = append(kept, filtered[i])
				}
			}
			filtered = kept
		}

		// Current outages when the type is not given
		outageType := "current"
		if outageTypeArg.is == given {
			outageType = outageTypeArg.value
		}
		if outageType == "current" {
			keep(func(item *feeds.EquipmentOutage) bool { return !item.IsUpcomingOutage.Is("Y") })
		}
		if outageType == "upcoming" {
			keep(func(item *feeds.EquipmentOutage) bool { return item.IsUpcomingOutage.Is("Y") })
		}

		equipmentType := equipmentTypeArg.orEmpty()
		if equipmentType == "elevator" {
			keep(func(item *feeds.EquipmentOutage) bool { return item.EquipmentType.Is("EL") })
		}
		if equipmentType == "escalator" {
			keep(func(item *feeds.EquipmentOutage) bool { return item.EquipmentType.Is("ES") })
		}

		// Normalize both sides so "union square" / "34th st" match "14 St-Union Sq" / "34 St-Herald Sq",
		// and match at a word start so "25th st" doesn't match "125 St"
		hasStationQuery := stationArg.trimmed() != ""
		stationQuery := ""
		if hasStationQuery {
			stationQuery = " " + stations.NormalizeStationName(stationArg.value)
		}
		// atStation fails for a station name that is not a string
		atStation := func(name feeds.Value) (bool, error) {
			if !hasStationQuery {
				return false, nil
			}
			text := "" // a missing name
			if !name.Nullish() {
				var ok bool
				if text, ok = name.Str(); !ok {
					return false, errors.New("name.toLowerCase is not a function")
				}
			}
			return strings.Contains(" "+stations.NormalizeStationName(text), stationQuery), nil
		}
		if hasStationQuery {
			kept := make([]feeds.EquipmentOutage, 0, len(filtered))
			for i := range filtered {
				here, err := atStation(filtered[i].Station)
				if err != nil {
					return Result{}, err
				}
				if here {
					kept = append(kept, filtered[i])
				}
			}
			filtered = kept
		}

		if adaOnlyArg.truthy() {
			keep(func(item *feeds.EquipmentOutage) bool { return item.ADA.Is("Y") })
		}

		const maxOutages = 25
		outages := make([]*compat.Object, 0, min(len(filtered), maxOutages))
		for i := range filtered[:min(len(filtered), maxOutages)] {
			item := &filtered[i]
			equipment := "Escalator"
			if item.EquipmentType.Is("EL") {
				equipment = "Elevator"
			}
			status := "Currently Out"
			if item.IsUpcomingOutage.Is("Y") {
				status = "Upcoming Work"
			}
			// The MTA gives New York local times as "MM/DD/YYYY hh:mm:ss PM"; same ISO form as other tools
			outageStart, startOK, err := mtaLocalTimeToIso(item.OutageDate)
			if err != nil {
				return Result{}, err
			}
			estimatedReturn, returnOK, err := mtaLocalTimeToIso(item.EstimatedReturnToService)
			if err != nil {
				return Result{}, err
			}
			outage := compat.NewObject().
				Set("station", item.Station.Any()).
				Set("lines", item.TrainNo.Any()).
				Set("equipment", equipment).
				Set("equipmentId", item.Equipment.Any()).
				Set("serving", item.Serving.Any()).
				Set("ada", item.ADA.Is("Y")).
				Set("status", status).
				Set("reason", item.Reason.Any())
			// A date in another format is shown as the feed has it
			if startOK {
				outage.Set("outageStart", outageStart)
			} else {
				outage.Set("outageStart", item.OutageDate.Any())
			}
			// The same, but a missing or empty date is null
			switch {
			case returnOK:
				outage.Set("estimatedReturn", estimatedReturn)
			case item.EstimatedReturnToService.Truthy():
				outage.Set("estimatedReturn", item.EstimatedReturnToService.Any())
			default:
				outage.Set("estimatedReturn", nil)
			}
			// null when the equipment list has no route for it
			outage.Set("alternativeRoute", nil)
			if isPrimitive(item.Equipment) {
				if listed := equipmentByID[item.Equipment]; listed != nil && listed.AlternativeRoute.Truthy() {
					outage.Set("alternativeRoute", listed.AlternativeRoute.Any())
				}
			}
			outages = append(outages, outage)
		}

		result := compat.NewObject().Set("total", len(filtered)).Set("returned", len(outages)).Set("outages", outages)
		message := fmt.Sprintf("Found %d equipment outages", len(filtered))
		if len(filtered) > len(outages) {
			message += fmt.Sprintf(" (showing %d; narrow with station, equipment_type or ada_only to see the rest)", len(outages))
		}

		// What the MTA has at the matching stations, so "no outages" isn't mistaken for "elevators
		// working" at a station that has none.
		if hasStationQuery {
			listed := compat.NewOMap[string, *listedEquipment]()
			for i := range equipmentList {
				e := &equipmentList[i]
				if !e.IsActive.Is("Y") {
					continue
				}
				if here, err := atStation(e.Station); err != nil {
					return Result{}, err
				} else if !here {
					continue
				}
				key := e.Station.String() + "|" + e.TrainNo.String()
				entry, found := listed.Get(key)
				if !found {
					entry = &listedEquipment{station: e.Station, lines: e.TrainNo}
					listed.Set(key, entry)
				}
				if e.EquipmentType.Is("EL") {
					entry.elevators++
				}
				if e.EquipmentType.Is("ES") {
					entry.escalators++
				}
			}
			equipmentListed := make([]*compat.Object, 0, listed.Len())
			for _, entry := range listed.Values() {
				equipmentListed = append(equipmentListed, compat.NewObject().
					Set("station", entry.station.Any()).
					Set("lines", entry.lines.Any()).
					Set("elevators", entry.elevators).
					Set("escalators", entry.escalators))
			}
			// Equipment records can use their own station names. Check the
			// station index when neither feed recognizes the requested name.
			if listed.Len() == 0 && len(filtered) == 0 {
				if err := h.stations.EnsureDataLoaded(ctx); err != nil {
					return Result{}, err
				}
				if len(h.stations.FindBestMatches(stationArg.trimmed())) == 0 {
					return h.errorResponse(queryData{stationArg.value}, `Station "`+stationArg.value+`" was not found. Accessibility is unknown. Check the name with find_station.`)
				}
			}
			if len(equipmentList) > 0 {
				result.Set("equipmentListed", equipmentListed)
				if listed.Len() == 0 && len(filtered) == 0 {
					message = `No elevators or escalators are listed at any station matching "` + stationArg.value + `". This does not establish accessibility.`
				} else {
					message += ` at stations matching "` + stationArg.value + `". See equipmentListed for the equipment reported at each station.`
				}
			} else {
				message += `. The equipment list is unavailable. Accessibility is unknown.`
			}
		}

		return h.createStandardResponse(result, message, false)
	})
}

// isPrimitive reports whether a feed value is anything but a JSON object or
// array. Only such values are compared by value.
func isPrimitive(v feeds.Value) bool {
	_, isObject := v.Any().(json.RawMessage)
	return !isObject
}

// mtaLocalTimeToIso is nyctime.MtaLocalTimeToIso for a value of the outage feed.
// ok is false for a missing value, null, or text in another format; err is
// non-nil for a value that is not a string, or a date before New York had a
// time zone.
func mtaLocalTimeToIso(value feeds.Value) (iso string, ok bool, err error) {
	if value.Nullish() {
		return "", false, nil
	}
	text, isString := value.Str()
	if !isString {
		return "", false, errors.New("text?.trim is not a function")
	}
	return nyctime.MtaLocalTimeToIso(text)
}
