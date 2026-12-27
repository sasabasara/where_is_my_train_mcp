// Package alerts turns the MTA subway alerts feed into the alerts
// (alertservice.go) and service disruptions (servicedisruptions.go) the tools
// report.
//
// The feed is JSON whose field types are not guaranteed. A value that goes into
// the tool output as it is, or is only tested for truthiness, is kept as a
// feeds.Value; where text is needed, a value that is not a string is an error,
// and the tool answers "temporarily unavailable".
package alerts

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"

	"whereismytrain/internal/env"
	"whereismytrain/internal/feeds"
	"whereismytrain/internal/jsx"
	"whereismytrain/internal/stations"
)

// Alert severities.
const (
	SeverityCritical = "CRITICAL"
	SeverityMajor    = "MAJOR"
	SeverityMinor    = "MINOR"
	SeverityPlanned  = "PLANNED"
)

// Alert categories.
const (
	CategoryDelays         = "DELAYS"
	CategorySuspensions    = "SUSPENSIONS"
	CategoryReroutes       = "REROUTES"
	CategoryPlannedWork    = "PLANNED_WORK"
	CategoryStationNotices = "STATION_NOTICES"
	CategoryOther          = "OTHER"
)

// MTA Mercury priorities (gtfs-realtime-service-status.proto, MercuryEntitySelector.Priority).
// The feed encodes them as the last segment of sort_order, e.g. "MTASBWY:6:26" = PRIORITY_DELAYS.
// Higher numbers are more severe. Severity/category buckets below are our grouping of those values.
var severityByPriority = map[float64]string{
	30: SeverityCritical, // severe delays
	33: SeverityCritical, // substitute buses
	34: SeverityCritical, // part suspended
	35: SeverityCritical, // suspended
	13: SeverityMajor,    // reduced service
	26: SeverityMajor,    // delays
	27: SeverityMajor,    // cancellations
	28: SeverityMajor,    // delays and cancellations
	29: SeverityMajor,    // stops skipped
	31: SeverityMajor,    // detour
	32: SeverityMajor,    // reroute
	1:  SeverityPlanned,  // no scheduled service
	14: SeverityPlanned, 15: SeverityPlanned, 16: SeverityPlanned, 17: SeverityPlanned,
	18: SeverityPlanned, 19: SeverityPlanned, 20: SeverityPlanned, 21: SeverityPlanned, 23: SeverityPlanned,
}

var categoryByPriority = map[float64]string{
	12: CategoryDelays, 13: CategoryDelays, 24: CategoryDelays, 26: CategoryDelays, 27: CategoryDelays, 28: CategoryDelays, 30: CategoryDelays,
	33: CategorySuspensions, 34: CategorySuspensions, 35: CategorySuspensions,
	22: CategoryReroutes, 25: CategoryReroutes, 29: CategoryReroutes, 31: CategoryReroutes, 32: CategoryReroutes,
	1: CategoryPlannedWork, 14: CategoryPlannedWork, 15: CategoryPlannedWork, 16: CategoryPlannedWork, 17: CategoryPlannedWork,
	18: CategoryPlannedWork, 19: CategoryPlannedWork, 20: CategoryPlannedWork, 21: CategoryPlannedWork, 23: CategoryPlannedWork,
	3: CategoryStationNotices, 10: CategoryStationNotices,
}

// TypeError reports a feed value that is not a string where text is needed. Its
// text is what JavaScript says when a string method is called on such a value.
type TypeError string

func (e TypeError) Error() string { return string(e) }

// Period is one active period of an alert, in Unix milliseconds. End is nil
// for an open-ended period.
type Period struct {
	Start float64
	End   *float64
}

// SubwayAlert is a parsed alert.
type SubwayAlert struct {
	// ID is the entity's id as the feed has it. MergeSplitAlerts needs a string.
	ID     feeds.Value
	Header string
	// Description is nil when the alert has no description text.
	Description *string
	// AlertType is the Mercury alert_type, ready for the tool output: nil when it is
	// absent or null, or the feed's value (a string such as "Delays" in today's feed).
	AlertType any
	Priority  float64
	Severity  string
	Category  string
	// AffectedLines are the truthy route_id values of the informed entities,
	// without repeats; AffectedStopIDs the same for stop_id.
	AffectedLines   []feeds.Value
	AffectedStopIDs []feeds.Value
	IsActive        bool
	// ActivePeriod is the period in effect now, else the next one, else nil.
	ActivePeriod *Period
	// UpdatedAt is in Unix milliseconds; nil when the feed has no update time.
	UpdatedAt *float64
}

// RiderLines returns the affected lines as riders know them. It fails when a
// route_id is not a string.
func (a *SubwayAlert) RiderLines() ([]string, error) {
	ids := make([]string, len(a.AffectedLines))
	for i, route := range a.AffectedLines {
		id, ok := route.Str()
		if !ok {
			return nil, TypeError("routeId.trim is not a function")
		}
		ids[i] = id
	}
	return stations.RiderLines(ids), nil
}

// Service reads the alerts feed and analyses it.
type Service struct {
	env      *env.Env
	feeds    *feeds.Service
	stations *stations.Service
}

// New returns the alert service of one server: e is the clock, f the source
// of the alerts feed, s resolves stop IDs to station names.
func New(e *env.Env, f *feeds.Service, s *stations.Service) *Service {
	return &Service{env: e, feeds: f, stations: s}
}

// englishText returns the plain-English translation (the feed also carries an
// "en-html" one), or the first one when none is marked "en", with icons shown
// as words. Missing text is "".
func englishText(translated feeds.AlertText) (string, error) {
	translations := translated.Translation
	var en *feeds.AlertTranslation
	for i := range translations {
		if translations[i].Language.Is("en") {
			en = &translations[i]
			break
		}
	}
	if en == nil && len(translations) > 0 {
		en = &translations[0]
	}
	if en == nil || en.Text.Nullish() {
		return ShowIcons(""), nil
	}
	text, ok := en.Text.Str()
	if !ok {
		return "", TypeError("text.replace is not a function")
	}
	return ShowIcons(text), nil
}

// Both patterns ignore case for ASCII letters only. The letters are spelled out
// in both cases because Go's (?i) also matches the long s (U+017F) for "s" and
// the Kelvin sign (U+212A) for "k".
var (
	reAccessibilityIcon = regexp.MustCompile(`\[` + anyCase("accessibility icon") + `\]`)
	reIcon              = regexp.MustCompile(`\[([a-zA-Z][a-zA-Z -]*?) ` + anyCase("icon") + `\]`)
)

// anyCase spells out an ASCII literal as a case-insensitive pattern.
func anyCase(literal string) string {
	var b strings.Builder
	for _, r := range literal {
		if r >= 'a' && r <= 'z' {
			b.WriteByte('[')
			b.WriteRune(r)
			b.WriteRune(r - 'a' + 'A')
			b.WriteByte(']')
		} else {
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	return b.String()
}

// ShowIcons replaces the icon placeholders in an alert's text by words.
//
// The plain-text alerts mark MTA icons as "[accessibility icon]" / "[shuttle bus icon]"; mta.info
// draws them as pictures. Show them as words, so a reply read aloud doesn't say "icon".
// Line bullets like "[L]" stay as they are.
func ShowIcons(text string) string {
	text = reAccessibilityIcon.ReplaceAllLiteralString(text, "(accessible)")
	return reIcon.ReplaceAllString(text, "(${1})")
}

// priorityOf returns the Mercury priority in a sort_order: the number after the
// last colon of "MTASBWY:6:26", or 0.
func priorityOf(sortOrder feeds.Value) float64 {
	text, ok := sortOrder.Str()
	if !ok {
		return 0
	}
	last := text[strings.LastIndexByte(text, ':')+1:]
	n := feeds.StringToNumber(last)
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return 0
	}
	return n
}

// uniqueValues keeps the first of each value, in order. Strings, numbers and
// booleans are compared by value; an object or array from the feed is never a
// repeat.
func uniqueValues(values []feeds.Value) []feeds.Value {
	out := make([]feeds.Value, 0, len(values))
	seen := map[feeds.Value]bool{}
	for _, v := range values {
		if _, isObject := v.JS().(json.RawMessage); !isObject {
			if seen[v] {
				continue
			}
			seen[v] = true
		}
		out = append(out, v)
	}
	return out
}

// ParseAlert parses one feed entity; now is in Unix milliseconds. It returns
// nil, nil for an entity without an alert, and an error for a translation text
// that is neither a string nor missing.
func ParseAlert(entity *feeds.AlertEntity, now float64) (*SubwayAlert, error) {
	if entity == nil || entity.Alert == nil {
		return nil, nil
	}
	alert := entity.Alert

	informed := alert.InformedEntity
	mercury := alert.Mercury
	// The highest priority among the entities, at least 0; priorityOf never returns NaN
	priority := 0.0
	for i := range informed {
		priority = math.Max(priority, priorityOf(informed[i].Mercury.SortOrder))
	}

	periods := make([]Period, len(alert.ActivePeriod))
	for i, p := range alert.ActivePeriod {
		// A missing or zero start is 0; a missing or zero end leaves the period open-ended
		if p.Start.Truthy() {
			periods[i].Start = p.Start.Number() * 1000
		}
		if p.End.Truthy() {
			end := p.End.Number() * 1000
			periods[i].End = &end
		}
	}
	var current *Period
	for i := range periods {
		if p := &periods[i]; p.Start <= now && (p.End == nil || *p.End > now) {
			current = p
			break
		}
	}
	var upcoming []*Period
	for i := range periods {
		if periods[i].Start > now {
			upcoming = append(upcoming, &periods[i])
		}
	}
	slices.SortStableFunc(upcoming, func(a, b *Period) int { return sign(a.Start - b.Start) })

	header, err := englishText(alert.HeaderText)
	if err != nil {
		return nil, err
	}
	var description *string
	text, err := englishText(alert.DescriptionText)
	if err != nil {
		return nil, err
	}
	if text != "" {
		description = &text
	}

	var alertType any
	if !mercury.AlertType.Nullish() {
		alertType = mercury.AlertType.JS()
	}

	severity, ok := severityByPriority[priority]
	if !ok {
		severity = SeverityMinor
	}
	category, ok := categoryByPriority[priority]
	if !ok {
		category = CategoryOther
	}

	var lines, stopIDs []feeds.Value
	for i := range informed {
		if informed[i].RouteID.Truthy() {
			lines = append(lines, informed[i].RouteID)
		}
		if informed[i].StopID.Truthy() {
			stopIDs = append(stopIDs, informed[i].StopID)
		}
	}

	// The period in effect now, else the next one, else nil
	activePeriod := current
	if activePeriod == nil && len(upcoming) > 0 {
		activePeriod = upcoming[0]
	}
	if activePeriod != nil {
		period := *activePeriod
		activePeriod = &period
	}

	var updatedAt *float64
	if mercury.UpdatedAt.Truthy() {
		ms := mercury.UpdatedAt.Number() * 1000
		updatedAt = &ms
	}

	return &SubwayAlert{
		ID:              entity.ID,
		Header:          header,
		Description:     description,
		AlertType:       alertType,
		Priority:        priority,
		Severity:        severity,
		Category:        category,
		AffectedLines:   uniqueValues(lines),
		AffectedStopIDs: uniqueValues(stopIDs),
		IsActive:        len(periods) == 0 || current != nil,
		ActivePeriod:    activePeriod,
		UpdatedAt:       updatedAt,
	}, nil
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

// AlertFilters is the argument of GetSubwayAlerts. An empty Line, Severity or
// Category does not filter; a Severity or Category of "ALL" does not either.
type AlertFilters struct {
	Line       string
	ActiveOnly bool
	Severity   string
	Category   string
}

var reSplitAlertID = regexp.MustCompile(`^(lmm:alert:\d+):\d+$`)

// MergeSplitAlerts merges the entities that belong to one incident.
//
// The MTA splits one incident into one entity per priority, e.g. "lmm:alert:268751:34"
// (2 train, Part Suspended) and "lmm:alert:268751:26" (5 train, Delays), same text.
// Merge them so riders see one alert covering all its lines, at its highest severity.
//
// The alerts passed in are not modified. It fails with a TypeError for an alert
// whose ID is not a string.
func MergeSplitAlerts(alerts []*SubwayAlert) ([]*SubwayAlert, error) {
	merged := jsx.NewOMap[string, *SubwayAlert]()
	for _, alert := range alerts {
		id, ok := alert.ID.Str()
		if !ok {
			return nil, TypeError("alert.id.match is not a function")
		}
		key := id
		if m := reSplitAlertID.FindStringSubmatch(id); m != nil {
			key = m[1]
		}
		existing, found := merged.Get(key)
		if !found {
			first := *alert
			first.ID = feeds.StringValue(key)
			merged.Set(key, &first)
			continue
		}
		primary, secondary := existing, alert
		if alert.Priority > existing.Priority {
			primary, secondary = alert, existing
		}
		both := *primary
		both.ID = feeds.StringValue(key)
		both.AffectedLines = uniqueValues(slices.Concat(primary.AffectedLines, secondary.AffectedLines))
		both.AffectedStopIDs = uniqueValues(slices.Concat(primary.AffectedStopIDs, secondary.AffectedStopIDs))
		both.IsActive = primary.IsActive || secondary.IsActive
		merged.Set(key, &both)
	}
	return merged.Values(), nil
}

// GetSubwayAlerts returns the parsed subway alerts that pass the filters, most
// severe first (by MTA priority, then most recently updated).
func (s *Service) GetSubwayAlerts(ctx context.Context, filters AlertFilters) ([]*SubwayAlert, error) {
	feed, err := s.feeds.FetchMTAAlerts(ctx)
	if err != nil {
		return nil, err
	}
	if feed == nil {
		return nil, errors.New("alerts: no feed")
	}
	return filterAlerts(feed, float64(s.env.NowMs()), filters)
}

// filterAlerts parses, merges, filters and sorts the alerts of a feed.
func filterAlerts(feed *feeds.AlertFeed, now float64, filters AlertFilters) ([]*SubwayAlert, error) {
	line := jsx.Trim(filters.Line)

	parsed := make([]*SubwayAlert, 0, len(feed.Entity))
	for i := range feed.Entity {
		alert, err := ParseAlert(&feed.Entity[i], now)
		if err != nil {
			return nil, err
		}
		if alert != nil {
			parsed = append(parsed, alert)
		}
	}
	merged, err := MergeSplitAlerts(parsed)
	if err != nil {
		return nil, err
	}

	// The line filter only sees what the active filter left: it fails on a route_id
	// that is not a string, and an alert already dropped must not cause that.
	kept := merged[:0:0]
	for _, a := range merged {
		if !filters.ActiveOnly || a.IsActive {
			kept = append(kept, a)
		}
	}
	if line != "" {
		onLine := kept[:0:0]
		for _, a := range kept {
			matches := false
			for _, route := range a.AffectedLines {
				id, ok := route.Str()
				if !ok {
					return nil, TypeError("routeId.toUpperCase is not a function")
				}
				if stations.RouteMatchesLine(id, line) {
					matches = true
					break
				}
			}
			if matches {
				onLine = append(onLine, a)
			}
		}
		kept = onLine
	}
	out := make([]*SubwayAlert, 0, len(kept))
	for _, a := range kept {
		if filters.Severity != "" && filters.Severity != "ALL" && a.Severity != filters.Severity {
			continue
		}
		if filters.Category != "" && filters.Category != "ALL" && a.Category != filters.Category {
			continue
		}
		out = append(out, a)
	}

	// Highest priority first, then most recently updated; no update time counts as 0
	slices.SortStableFunc(out, func(a, b *SubwayAlert) int {
		if d := b.Priority - a.Priority; d != 0 {
			return sign(d)
		}
		return sign(orZero(b.UpdatedAt) - orZero(a.UpdatedAt))
	})
	return out, nil
}

func orZero(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}
