package stations

import (
	"regexp"
	"slices"
	"strings"

	"whereismytrain/internal/compat"
)

var majorHubs = map[string]bool{
	"times sq-42 st":                    true,
	"grand central-42 st":               true,
	"42 st-port authority bus terminal": true,
	"42 st-bryant pk":                   true,
	"14 st-union sq":                    true,
	"34 st-herald sq":                   true,
	"34 st-penn station":                true,
	"59 st-columbus circle":             true,
	"lexington av/59 st":                true,
	"atlantic av-barclays ctr":          true,
	"fulton st":                         true,
	"jay st-metrotech":                  true,
	"broadway junction":                 true,
}

// Whole-query nicknames riders use that don't appear in GTFS names
var queryAliases = map[string]string{
	"wtc":                    "world trade center",
	"grand central terminal": "grand central-42 st",
	"citi field":             "mets-willets point",
	"atlantic terminal":      "atlantic av-barclays ctr",
}

var ordinalWords = map[string]string{
	"first": "1", "second": "2", "third": "3", "fourth": "4", "fifth": "5",
	"sixth": "6", "seventh": "7", "eighth": "8", "ninth": "9", "tenth": "10",
}

// The replacements of NormalizeStationName, in order. \b and \d are ASCII;
// whitespace is "[" + compat.Space + "]", which is more than Go's \s.
var (
	rePunctuation  = regexp.MustCompile(`[.'’]`)
	reOrdinalWords = regexp.MustCompile(`\b(first|second|third|fourth|fifth|sixth|seventh|eighth|ninth|tenth)\b`)
	reStreetRange  = regexp.MustCompile(`\b(\d+)-(\d+) sts\b`)
	reOrdinal      = regexp.MustCompile(`\b(\d+)(st|nd|rd|th)\b`)
	// Riders often leave out the street types in these intersections.
	reNumberedCorner = regexp.MustCompile(`^(\d+)(?: avenue)? *(?:and|&) *(\d+)(?: street)?$`)
	reLexCorner      = regexp.MustCompile(`^lex(?:ington)?(?: avenue)? (?:(?:and|&) )?(\d+)(?: street)?$`)
	reLeadingW       = regexp.MustCompile(`^w\b`)
	reLeadingE       = regexp.MustCompile(`^e\b`)
	reDashSlash      = regexp.MustCompile(`[\-/]`)
	reParens         = regexp.MustCompile(`[()]`)
	reSpaces         = regexp.MustCompile(`[` + compat.Space + `]+`)

	abbreviations = []struct {
		re   *regexp.Regexp
		full string
	}{
		{regexp.MustCompile(`\bave?\b`), "avenue"},
		{regexp.MustCompile(`\bst\b`), "street"},
		{regexp.MustCompile(`\bpkwy\b`), "parkway"},
		{regexp.MustCompile(`\bblvd\b`), "boulevard"},
		{regexp.MustCompile(`\b(?:sq|sqaure)\b`), "square"},
		{regexp.MustCompile(`\bctr\b`), "center"},
		{regexp.MustCompile(`\bpk\b`), "park"},
		{regexp.MustCompile(`\bhts\b`), "heights"},
		{regexp.MustCompile(`\bwash\b`), "washington"},
		{regexp.MustCompile(`\bhwy\b`), "highway"},
		{regexp.MustCompile(`\bft\b`), "fort"},
		{regexp.MustCompile(`\bmt\b`), "mount"},
		// Station names write Saint as "St", which is read as street above: "saint george" has to become what "St George" becomes
		{regexp.MustCompile(`\bsaint\b`), "street"},
	}
)

// NormalizeStationName reduces a station name to the form names are compared in.
//
// Applied to both the query and GTFS names, so "34th street", "W 4th St" and
// "Jackson Heights" line up with "34 St", "W 4 St-Wash Sq" and "Jackson Hts".
// Street ranges are spelled out, so "182nd st" and "50th st" find "182-183 Sts" and "47-50 Sts".
// Periods, apostrophes (straight or curly) and spelled-out ordinals don't matter: "St. George",
// "Princes Bay" and "Fifth Avenue" find "St George", "Prince's Bay" and "5 Av".
func NormalizeStationName(name string) string {
	s := compat.Trim(ToLowerCase(name))
	s = rePunctuation.ReplaceAllLiteralString(s, "")
	s = reOrdinalWords.ReplaceAllStringFunc(s, func(word string) string { return ordinalWords[word] })
	s = reStreetRange.ReplaceAllString(s, "${1} street ${2} street")
	s = reOrdinal.ReplaceAllString(s, "${1}")
	for _, abbreviation := range abbreviations {
		s = abbreviation.re.ReplaceAllLiteralString(s, abbreviation.full)
	}
	s = reLeadingW.ReplaceAllLiteralString(s, "west")
	s = reLeadingE.ReplaceAllLiteralString(s, "east")
	s = reDashSlash.ReplaceAllLiteralString(s, " ")
	s = reParens.ReplaceAllLiteralString(s, "")
	s = reSpaces.ReplaceAllLiteralString(s, " ")
	s = compat.Trim(s)
	// Expand only complete intersections. Include the final street type so
	// that Lex 5 cannot match Lexington Av/53 St or Lexington Av/59 St.
	s = reNumberedCorner.ReplaceAllString(s, "$1 avenue $2 street")
	s = reLexCorner.ReplaceAllString(s, "lexington avenue $1 street")
	if s == "delancey essex" || s == "delancey and essex" || s == "delancey & essex" {
		return "delancey street essex street"
	}
	return s
}

// stopIndex is what findBestMatches needs to know about the parent stations of
// a stops.txt, worked out once when the file is loaded.
type stopIndex struct {
	parents []indexedStop
}

type indexedStop struct {
	stop       Stop
	nameLower  string   // the name in lower case, trimmed
	normalized string   // the name as NormalizeStationName gives it
	words      []string // the words of normalized
	nameLength int      // length of the name in UTF-16 units
	isHub      bool
}

func newStopIndex(stops []Stop) *stopIndex {
	index := &stopIndex{}
	for _, stop := range stops {
		// Only parent stations take part in matching
		if stop.LocationType != "1" {
			continue
		}
		nameLower := compat.Trim(ToLowerCase(stop.StopName))
		normalized := NormalizeStationName(stop.StopName)
		index.parents = append(index.parents, indexedStop{
			stop:       stop,
			nameLower:  nameLower,
			normalized: normalized,
			words:      strings.Split(normalized, " "),
			nameLength: compat.Len(stop.StopName),
			isHub:      majorHubs[nameLower],
		})
	}
	return index
}

// FindBestMatches returns the parent stations whose name fits the query, best
// first. Service.FindBestMatches does the same on the loaded stops without
// normalizing their names again.
func FindBestMatches(query string, stops []Stop) []StationMatch {
	return newStopIndex(stops).findBestMatches(query)
}

func (index *stopIndex) findBestMatches(query string) []StationMatch {
	alias := compat.Trim(ToLowerCase(query))
	if full, ok := queryAliases[alias]; ok {
		query = full
	}
	normalizedQuery := NormalizeStationName(query)
	originalQuery := compat.Trim(ToLowerCase(query))

	if originalQuery == "" {
		return []StationMatch{}
	}

	// Partial matching needs 4+ chars, or 3 letters ("jfk"); bare numbers like "23" would match everything
	queryLength := compat.Len(normalizedQuery)
	partial := queryLength > 3 || (queryLength == 3 && strings.ContainsFunc(normalizedQuery, isASCIILower))

	type scored struct {
		match      StationMatch
		nameLength int
	}
	var results []scored

	for i := range index.parents {
		stop := &index.parents[i]
		hubBonus := 0
		if stop.isHub {
			hubBonus = 5
		}

		score := 0
		matchType := ""

		if stop.nameLower == originalQuery {
			score = 100 + hubBonus
			matchType = MatchExact
		} else if stop.normalized == normalizedQuery {
			score = 90 + hubBonus
			matchType = MatchNormalized
		} else if partial {
			if slices.Contains(stop.words, normalizedQuery) {
				score = 70 + hubBonus
				matchType = MatchPartialWord
			} else if strings.HasPrefix(stop.normalized, normalizedQuery) {
				score = 60 + hubBonus
				matchType = MatchPartialStarts
			} else if strings.Contains(" "+stop.normalized, " "+normalizedQuery) {
				// Word-start only: "42 street" must not match "Van Cortlandt Park-242 St"
				score = 50 + hubBonus
				matchType = MatchPartialContains
			}
		}

		if matchType != "" {
			results = append(results, scored{
				match: StationMatch{
					StopID:        stop.stop.StopID,
					StopName:      stop.stop.StopName,
					Score:         score,
					MatchType:     matchType,
					IsHub:         stop.isHub,
					LocationType:  stop.stop.LocationType,
					ParentStation: stop.stop.ParentStation,
					StopLat:       stop.stop.StopLat,
					StopLon:       stop.stop.StopLon,
				},
				nameLength: stop.nameLength,
			})
		}
	}

	// Sort by score desc, then name length asc
	slices.SortStableFunc(results, func(a, b scored) int {
		if a.match.Score != b.match.Score {
			return b.match.Score - a.match.Score
		}
		return a.nameLength - b.nameLength
	})

	matches := make([]StationMatch, len(results))
	for i, result := range results {
		matches[i] = result.match
	}
	return matches
}

func isASCIILower(r rune) bool { return r >= 'a' && r <= 'z' }

// GroupByName makes one group per station name.
func GroupByName(matches []StationMatch) []StationGroup {
	return groupBy(matches, func(match StationMatch) string { return match.StopName })
}

// GroupByComplex makes one group per station complex, so "23 St" yields four
// separate stations while Times Sq-42 St and 42 St-Port Authority (one complex)
// yield one. The name of the best-scoring member is used for the group.
//
// complexOf returns the complex of a stop ID, and false when it has none; such
// a stop is a group of its own.
func GroupByComplex(matches []StationMatch, complexOf func(stopID string) (string, bool)) []StationGroup {
	return groupBy(matches, func(match StationMatch) string {
		if complex, ok := complexOf(match.StopID); ok {
			return complex
		}
		return "stop:" + match.StopID
	})
}

func groupBy(matches []StationMatch, keyOf func(match StationMatch) string) []StationGroup {
	groups := compat.NewOMap[string, *StationGroup]()

	for _, match := range matches {
		key := keyOf(match)
		if existing, ok := groups.Get(key); ok {
			existing.StopIDs = append(existing.StopIDs, match.StopID)
			if match.Score > existing.Score {
				existing.Score = match.Score
				existing.MatchType = match.MatchType
			}
		} else {
			groups.Set(key, &StationGroup{
				Name:      match.StopName,
				StopIDs:   []string{match.StopID},
				Score:     match.Score,
				MatchType: match.MatchType,
			})
		}
	}

	type sized struct {
		group      StationGroup
		nameLength int
	}
	ordered := make([]sized, 0, groups.Len())
	groups.Each(func(_ string, group *StationGroup) {
		ordered = append(ordered, sized{group: *group, nameLength: compat.Len(group.Name)})
	})
	slices.SortStableFunc(ordered, func(a, b sized) int {
		if a.group.Score != b.group.Score {
			return b.group.Score - a.group.Score
		}
		return a.nameLength - b.nameLength
	})

	result := make([]StationGroup, len(ordered))
	for i, item := range ordered {
		result[i] = item.group
	}
	return result
}
