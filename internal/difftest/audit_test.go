package difftest

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
)

// The independent audit checks a server against the raw MTA data rather than against the
// reference server's answers. The files in testdata/audit list which arrivals the recorded feeds
// predict at every station, worked out with protobufjs and a few lines of separate code (no server
// code); the checks below hold any server's answers against that.
//
//   - TestIndependentAudit runs them on the Go server (newCaller).
//   - TestAuditChecker runs the very same checks on the reference server's recorded answers:
//     that is what shows the checker itself is right.
//   - TestAuditCheckerCatches feeds it wrong answers, to show it is not passing by default.

// auditCorpora are the corpora with an audit file (testdata/audit).
var auditCorpora = []string{"A", "B", "C", "A-express"}

// auditArrival is one arrival the raw feeds predict: [stopId, tripId, routeId, time in Unix ms].
type auditArrival struct {
	StopID, TripID, RouteID string
	Time                    int64
}

func (a *auditArrival) UnmarshalJSON(b []byte) error {
	var fields []json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	if len(fields) != 4 {
		return fmt.Errorf("arrival has %d fields, want [stopId, tripId, routeId, time]", len(fields))
	}
	// A feed may leave an ID out (JSON null): it then stays empty.
	for i, target := range []*string{&a.StopID, &a.TripID, &a.RouteID} {
		var s *string
		if err := json.Unmarshal(fields[i], &s); err != nil {
			return err
		}
		if s != nil {
			*target = *s
		}
	}
	return json.Unmarshal(fields[3], &a.Time)
}

type auditStation struct {
	StopID string `json:"stopId"`
	Name   string `json:"name"`
	// Members are the stop IDs of every station in the same complex, this one included.
	Members []string `json:"members"`
	// Arrivals are all arrivals expected at the complex, by time.
	Arrivals []auditArrival `json:"arrivals"`
}

type auditFile struct {
	Corpus      string         `json:"corpus"`
	CapturedAt  int64          `json:"capturedAt"`
	PastGraceMs int64          `json:"pastGraceMs"`
	Stations    []auditStation `json:"stations"`
	Outages     []struct {
		Equipment string `json:"equipment"`
		Station   string `json:"station"`
	} `json:"outages"`
}

// auditStep is a line of testdata/scripts/audit-<corpus>.jsonl.gz: a script step plus what the
// call is about (a station's stop ID, or an outage's equipment ID).
type auditStep struct {
	Op        string          `json:"op"`
	Name      string          `json:"name"`
	Tool      string          `json:"tool"`
	Args      json.RawMessage `json:"args"`
	Tag       string          `json:"tag"`
	Station   string          `json:"station"`
	Equipment string          `json:"equipment"`
}

func loadAudit(t testing.TB, corpus string) (*auditFile, []auditStep) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testdata, "audit", corpus+".json.gz"))
	if err != nil {
		t.Fatalf("%v (corpus %s needs its recorded audit file; see the package documentation)", err, corpus)
	}
	if raw, err = gunzip(raw); err != nil {
		t.Fatal(err)
	}
	var file auditFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("audit file of %s: %v", corpus, err)
	}
	if file.Corpus != corpus || file.CapturedAt == 0 || file.PastGraceMs != 30000 || len(file.Stations) == 0 {
		t.Fatalf("audit file of %s: corpus %q, capture time %d, grace %d ms, %d stations", corpus, file.Corpus, file.CapturedAt, file.PastGraceMs, len(file.Stations))
	}
	steps, err := ReadJSONL[auditStep](filepath.Join(testdata, "scripts", "audit-"+corpus+".jsonl.gz"))
	if err != nil {
		t.Fatal(err)
	}
	return &file, steps
}

// auditCounts are the checks that passed.
type auditCounts struct {
	Stations          int // stations whose arrivals were asked for
	Arrivals          int // arrivals listed in those answers
	RawComparisons    int // stations whose list matched the raw feeds in full
	DirectionChecks   int // arrivals of the N and S answers on the right platform
	DirectionListings int // N and S answers that are exactly the raw feeds' first arrivals on those platforms
	NameChecks        int // stations found by their full name
	TransferChecks    int // stations listed among their own connections
	NearestChecks     int // stations found at their own coordinates
	OutageSearches    int // recorded outages found by their station's name
}

func (c auditCounts) String() string {
	return fmt.Sprintf("%d stations, %d arrivals, %d raw comparisons, %d direction checks, %d direction listings, %d names, %d transfers, %d nearest, %d outages",
		c.Stations, c.Arrivals, c.RawComparisons, c.DirectionChecks, c.DirectionListings, c.NameChecks, c.TransferChecks, c.NearestChecks, c.OutageSearches)
}

// auditor holds one corpus's raw expectations and collects what the answers get wrong.
type auditor struct {
	file     *auditFile
	stations map[string]*auditStation
	counts   auditCounts
	failures []string
}

func newAuditor(file *auditFile) *auditor {
	a := &auditor{file: file, stations: map[string]*auditStation{}}
	for i := range file.Stations {
		a.stations[file.Stations[i].StopID] = &file.Stations[i]
	}
	return a
}

// check holds the answer to one call of the audit script against the raw data. text is the
// tool's JSON text; callErr is the error Call returned, if any.
func (a *auditor) check(step auditStep, text string, callErr error) {
	about := step.Station
	if step.Tag == "audit.outage" {
		about = "outage " + step.Equipment
	}
	fail := func(err error) {
		a.failures = append(a.failures, fmt.Sprintf("%s: %s: %v", about, strings.TrimPrefix(step.Tag, "audit."), err))
	}
	if callErr != nil {
		fail(fmt.Errorf("the call failed: %v", callErr))
		return
	}
	station := a.stations[step.Station]
	if station == nil && step.Tag != "audit.outage" {
		fail(fmt.Errorf("the audit file has no station %q", step.Station))
		return
	}
	var err error
	switch step.Tag {
	case "audit.arrivals":
		a.counts.Stations++
		err = a.checkArrivals(station, text)
	case "audit.N", "audit.S":
		err = a.checkDirection(station, strings.TrimPrefix(step.Tag, "audit."), text)
	case "audit.find":
		err = a.checkFind(station, text)
	case "audit.transfers":
		err = a.checkTransfers(station, text)
	case "audit.nearest":
		err = a.checkNearest(station, text)
	case "audit.outage":
		err = a.checkOutage(step.Equipment, text)
	default:
		err = fmt.Errorf("unknown audit call %q", step.Tag)
	}
	if err != nil {
		fail(err)
	}
}

// listedArrival is the part of a next_trains arrival the audit looks at.
type listedArrival struct {
	Line             string   `json:"line"`
	RouteID          *string  `json:"routeId"`
	Direction        *string  `json:"direction"`
	Destination      *string  `json:"destination"`
	ArrivalTimestamp *float64 `json:"arrivalTimestamp"`
	StopID           string   `json:"stopId"`
	TripID           string   `json:"tripId"`
}

// time is the predicted arrival in Unix ms, however the number is spelled.
func (l listedArrival) time() int64 {
	if l.ArrivalTimestamp == nil {
		return 0
	}
	return int64(math.Round(*l.ArrivalTimestamp))
}

// key identifies an arrival across the raw feed and an answer. The answer gives the feed's route
// ID as routeId only where it differs from the rider's line ("GS" for "S", "6X" for "6").
func (l listedArrival) key() string {
	route := l.Line
	if l.RouteID != nil {
		route = *l.RouteID
	}
	return fmt.Sprintf("%s|%s|%s|%d", l.StopID, l.TripID, route, l.time())
}

func (e auditArrival) key() string {
	return fmt.Sprintf("%s|%s|%s|%d", e.StopID, e.TripID, e.RouteID, e.Time)
}

func parseArrivals(text string) ([]listedArrival, error) {
	var answer struct {
		Status string `json:"status"`
		Data   *struct {
			Arrivals *[]listedArrival `json:"arrivals"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		return nil, fmt.Errorf("the answer is not JSON: %v", err)
	}
	if answer.Status != "success" {
		return nil, fmt.Errorf("status %q, want success", answer.Status)
	}
	if answer.Data == nil || answer.Data.Arrivals == nil {
		return nil, errors.New("the answer has no data.arrivals")
	}
	return *answer.Data.Arrivals, nil
}

var rawStopID = regexp.MustCompile(`^[A-Z]?\d{2,3}[NS]$`)

func parentStopID(stopID string) string {
	return strings.TrimSuffix(strings.TrimSuffix(stopID, "N"), "S")
}

func (a *auditor) checkArrivals(station *auditStation, text string) error {
	arrivals, err := parseArrivals(text)
	if err != nil {
		return err
	}
	a.counts.Arrivals += len(arrivals)
	members := map[string]bool{}
	for _, id := range station.Members {
		members[id] = true
	}
	for i, arrival := range arrivals {
		switch {
		case !members[parentStopID(arrival.StopID)]:
			return fmt.Errorf("arrival %d is at %s, outside the complex %v", i, arrival.StopID, station.Members)
		case arrival.time() < a.file.CapturedAt-a.file.PastGraceMs:
			return fmt.Errorf("arrival %d (%s) is %d ms before the capture time: more than 30 s in the past", i, arrival.key(), a.file.CapturedAt-arrival.time())
		case i > 0 && arrivals[i-1].time() > arrival.time():
			return fmt.Errorf("arrivals %d and %d are not in order of time (%d, %d)", i-1, i, arrivals[i-1].time(), arrival.time())
		case arrival.Direction != nil && *arrival.Direction == "Last Stop":
			return fmt.Errorf("arrival %d (%s) has direction \"Last Stop\"", i, arrival.key())
		case arrival.Destination != nil && rawStopID.MatchString(*arrival.Destination):
			return fmt.Errorf("arrival %d (%s) has a stop ID for a destination: %q", i, arrival.key(), *arrival.Destination)
		}
	}
	if err := checkListing(arrivals, station.Arrivals); err != nil {
		return err
	}
	a.counts.RawComparisons++
	return nil
}

// checkListing holds a list of at most 10 arrivals against everything the raw feeds expect, in
// order of time: the right number, nothing that is not expected, ending exactly at the cutoff
// (the time of the 10th expected arrival, or of the last one), nothing before the cutoff left out.
// Arrivals at the cutoff time itself may be listed in any choice: the feeds do not order them.
func checkListing(arrivals []listedArrival, expected []auditArrival) error {
	if want := min(10, len(expected)); len(arrivals) != want {
		return fmt.Errorf("%d arrivals listed, the raw feeds have %d: want %d", len(arrivals), len(expected), want)
	}
	allowed := map[string]bool{}
	for _, e := range expected {
		allowed[e.key()] = true
	}
	listed := map[string]bool{}
	for i, arrival := range arrivals {
		if !allowed[arrival.key()] {
			return fmt.Errorf("arrival %d (%s) is not in the raw feeds", i, arrival.key())
		}
		listed[arrival.key()] = true
	}
	if len(arrivals) == 0 {
		return nil
	}
	cutoff := expected[min(9, len(expected)-1)].Time
	if last := arrivals[len(arrivals)-1].time(); last != cutoff {
		return fmt.Errorf("the last arrival listed is at %d, the raw feeds' cutoff is %d", last, cutoff)
	}
	for _, e := range expected {
		if e.Time < cutoff && !listed[e.key()] {
			return fmt.Errorf("the raw feeds have %s before the cutoff, but it is not listed", e.key())
		}
	}
	return nil
}

func (a *auditor) checkDirection(station *auditStation, direction, text string) error {
	arrivals, err := parseArrivals(text)
	if err != nil {
		return err
	}
	for i, arrival := range arrivals {
		if !strings.HasSuffix(arrival.StopID, direction) {
			return fmt.Errorf("arrival %d is at %s: not a %s platform", i, arrival.StopID, direction)
		}
		a.counts.DirectionChecks++
	}
	// The list must also be the raw feeds' arrivals at those platforms.
	var expected []auditArrival
	for _, e := range station.Arrivals {
		if strings.HasSuffix(e.StopID, direction) {
			expected = append(expected, e)
		}
	}
	if err := checkListing(arrivals, expected); err != nil {
		return err
	}
	a.counts.DirectionListings++
	return nil
}

func (a *auditor) checkFind(station *auditStation, text string) error {
	var answer struct {
		Data *struct {
			Stations []struct {
				StopIDs []string `json:"stopIds"`
			} `json:"stations"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		return fmt.Errorf("the answer is not JSON: %v", err)
	}
	if answer.Data != nil {
		for _, found := range answer.Data.Stations {
			if _, ok := indexOf(found.StopIDs, station.StopID); ok {
				a.counts.NameChecks++
				return nil
			}
		}
	}
	return fmt.Errorf("searching for its name %q does not find stop %s", station.Name, station.StopID)
}

func (a *auditor) checkTransfers(station *auditStation, text string) error {
	var answer struct {
		Status string `json:"status"`
		Data   *struct {
			Connections []struct {
				StopID string `json:"stopId"`
			} `json:"connections"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		return fmt.Errorf("the answer is not JSON: %v", err)
	}
	if answer.Status != "success" {
		return fmt.Errorf("status %q, want success", answer.Status)
	}
	if answer.Data != nil {
		for _, connection := range answer.Data.Connections {
			if connection.StopID == station.StopID {
				a.counts.TransferChecks++
				return nil
			}
		}
	}
	return fmt.Errorf("stop %s is not among its own connections", station.StopID)
}

func (a *auditor) checkNearest(station *auditStation, text string) error {
	var answer struct {
		Data []struct {
			StopIDs []string `json:"stopIds"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		return fmt.Errorf("the answer is not JSON, or data is not a list: %v", err)
	}
	for _, near := range answer.Data {
		if _, ok := indexOf(near.StopIDs, station.StopID); ok {
			a.counts.NearestChecks++
			return nil
		}
	}
	return fmt.Errorf("stop %s is not found within 100 m of its own coordinates", station.StopID)
}

func (a *auditor) checkOutage(equipment, text string) error {
	var answer struct {
		Data *struct {
			Outages []struct {
				EquipmentID string `json:"equipmentId"`
			} `json:"outages"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		return fmt.Errorf("the answer is not JSON: %v", err)
	}
	if answer.Data != nil {
		for _, outage := range answer.Data.Outages {
			if outage.EquipmentID == equipment {
				a.counts.OutageSearches++
				return nil
			}
		}
	}
	return fmt.Errorf("the recorded outage of %s is not found by its station's name", equipment)
}

// report fails the test with the first failures and logs what was checked.
func (a *auditor) report(t *testing.T, who string) {
	t.Helper()
	const show = 25
	for i, failure := range a.failures {
		if i == show {
			t.Errorf("... and %d more failures", len(a.failures)-show)
			break
		}
		t.Error(failure)
	}
	t.Logf("%s, corpus %s: %d failure(s); passed: %s", who, a.file.Corpus, len(a.failures), a.counts)
}

// complete reports whether every check of the audit passed for every station and outage.
func (a *auditor) complete() error {
	n, c := len(a.file.Stations), a.counts
	if len(a.failures) > 0 || c.Stations != n || c.RawComparisons != n || c.DirectionListings != 2*n || c.NameChecks != n ||
		c.TransferChecks != n || c.NearestChecks != n || c.OutageSearches != len(a.file.Outages) {
		return fmt.Errorf("%d failures; of %d stations and %d outages passed: %s", len(a.failures), n, len(a.file.Outages), c)
	}
	return nil
}

// TestIndependentAudit holds the Go server (newCaller in wire_test.go) against the raw MTA data
// of four corpora, station by station, without the reference server's answers: next_trains for
// every station must list exactly the first arrivals the decoded feeds predict there, and
// find_station, station_transfers, nearest_station and elevator_and_escalator_status must find
// every station and every recorded outage.
func TestIndependentAudit(t *testing.T) {
	for _, corpus := range auditCorpora {
		t.Run(corpus, func(t *testing.T) {
			file, steps := loadAudit(t, corpus)
			recorded, err := library.Corpus(corpus)
			if err != nil {
				t.Fatal(err)
			}
			if recorded.CapturedAtMs != file.CapturedAt {
				t.Fatalf("the audit file is for capture time %d, the corpus was captured at %d (the two were made together and must match; see the package documentation)", file.CapturedAt, recorded.CapturedAtMs)
			}
			audit := newAuditor(file)
			skipped := false
			var unknown []string
			synctest.Test(t, func(t *testing.T) {
				defer func() { skipped = t.Skipped() }()
				h := NewHarness(t)
				h.Transport.Use(recorded)
				h.SetClock(recorded.CapturedAt())
				caller := newCaller(t, h.Env)
				for _, step := range steps {
					if step.Op != "call" {
						continue
					}
					res, err := caller.Call(t.Context(), step.Tool, step.Args)
					synctest.Wait()
					audit.check(step, res.Text, err)
				}
				unknown = h.Transport.Unknown()
			})
			if skipped {
				t.SkipNow()
			}
			for _, request := range unknown {
				t.Errorf("upstream request that the corpus cannot answer: %s", request)
			}
			audit.report(t, "Go server")
			if err := audit.complete(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestAuditChecker runs the audit's checks over the reference server's recorded answers to the
// same calls. They must all pass: a failure here is a bug in the checker or in the reference
// server, and either way has to be understood before the audit is trusted on the Go server.
func TestAuditChecker(t *testing.T) {
	for _, corpus := range auditCorpora {
		t.Run(corpus, func(t *testing.T) {
			file, steps := loadAudit(t, corpus)
			answers := loadCase(t, "audit-"+corpus)
			if len(answers.Expected) != len(steps) {
				t.Fatalf("%d steps but %d recorded answers (the files under testdata/scripts and testdata/expected were generated together and must match; see the package documentation)", len(steps), len(answers.Expected))
			}
			audit := newAuditor(file)
			for i, step := range steps {
				if step.Op != "call" {
					continue
				}
				switch recorded := answers.Expected[i]; {
				case recorded.Threw != nil:
					audit.check(step, "", errors.New(*recorded.Threw))
				default:
					audit.check(step, *recorded.Text, nil)
				}
			}
			audit.report(t, "reference server's answers")
			if err := audit.complete(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestAuditCheckerCatches gives the checker answers that are wrong in one way each. Every one
// must be reported, for the reason it is wrong.
func TestAuditCheckerCatches(t *testing.T) {
	file, steps := loadAudit(t, "A-express")
	answers := loadCase(t, "audit-A-express")

	// The recorded answer to one of the audit's calls about a station (or outage).
	find := func(tag, about string) (auditStep, string) {
		t.Helper()
		for i, step := range steps {
			if step.Tag == tag && (step.Station == about || step.Equipment == about) {
				return step, *answers.Expected[i].Text
			}
		}
		t.Fatalf("the audit script has no %s call for %s", tag, about)
		return auditStep{}, ""
	}
	// edit changes an answer through its parsed form.
	edit := func(text string, change func(answer map[string]any)) string {
		t.Helper()
		dec := json.NewDecoder(strings.NewReader(text))
		dec.UseNumber()
		var answer map[string]any
		if err := dec.Decode(&answer); err != nil {
			t.Fatal(err)
		}
		change(answer)
		out, err := json.Marshal(answer)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	arrivalsOf := func(answer map[string]any) []any { return answer["data"].(map[string]any)["arrivals"].([]any) }
	setArrivals := func(answer map[string]any, list []any) { answer["data"].(map[string]any)["arrivals"] = list }
	arrival := func(answer map[string]any, i int) map[string]any { return arrivalsOf(answer)[i].(map[string]any) }
	copyOf := func(m map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range m {
			out[k] = v
		}
		return out
	}

	// Grand Central-42 St: the 4, 5, 6 (with relabelled 6X trains), the 7 (7X) and the shuttle (GS).
	const hub = "631"
	station := newAuditor(file).stations[hub]
	step, good := find("audit.arrivals", hub)
	if len(station.Arrivals) < 30 {
		t.Fatalf("station %s has only %d expected arrivals", hub, len(station.Arrivals))
	}

	// A wrong answer, and what the checker must say about it.
	type wrong struct {
		name   string
		step   auditStep
		text   string
		err    error
		reason string
	}
	var cases []wrong
	add := func(name string, step auditStep, text, reason string) {
		cases = append(cases, wrong{name: name, step: step, text: text, reason: reason})
	}

	add("error status", step, edit(good, func(a map[string]any) { a["status"] = "error" }), `status "error", want success`)
	add("no arrivals", step, edit(good, func(a map[string]any) { a["data"] = nil }), "the answer has no data.arrivals")
	add("another station's platform", step, edit(good, func(a map[string]any) { arrival(a, 0)["stopId"] = "101N" }), "arrival 0 is at 101N, outside the complex")
	add("too far in the past", step, edit(good, func(a map[string]any) { arrival(a, 0)["arrivalTimestamp"] = file.CapturedAt - 30001 }), "more than 30 s in the past")
	add("out of order", step, edit(good, func(a map[string]any) {
		list := arrivalsOf(a)
		list[0], list[len(list)-1] = list[len(list)-1], list[0]
	}), "are not in order of time")
	add("Last Stop", step, edit(good, func(a map[string]any) { arrival(a, 3)["direction"] = "Last Stop" }), `has direction "Last Stop"`)
	add("stop ID as destination", step, edit(good, func(a map[string]any) { arrival(a, 3)["destination"] = "H19N" }), `has a stop ID for a destination: "H19N"`)
	add("one too few", step, edit(good, func(a map[string]any) { setArrivals(a, arrivalsOf(a)[:9]) }), "9 arrivals listed, the raw feeds have")
	add("one too many", step, edit(good, func(a map[string]any) {
		list := arrivalsOf(a)
		setArrivals(a, append(list, copyOf(list[len(list)-1].(map[string]any))))
	}), "11 arrivals listed, the raw feeds have")
	add("a trip the feeds do not have", step, edit(good, func(a map[string]any) { arrival(a, 2)["tripId"] = "000000_X..N" }), "arrival 2 (")
	add("a time the feeds do not have", step, edit(good, func(a map[string]any) {
		last := arrival(a, 9)
		ms, _ := last["arrivalTimestamp"].(json.Number).Int64()
		last["arrivalTimestamp"] = ms + 1000
	}), "is not in the raw feeds")
	// The first arrival left out and a later train added instead: all real trains, but not the first ten.
	add("past the cutoff", step, edit(good, func(a map[string]any) {
		list := arrivalsOf(a)
		later := copyOf(list[9].(map[string]any))
		next := station.Arrivals[len(station.Arrivals)-1]
		later["stopId"], later["tripId"], later["arrivalTimestamp"] = next.StopID, next.TripID, next.Time
		later["line"], later["routeId"] = next.RouteID, next.RouteID
		setArrivals(a, append(list[1:], later))
	}), "the last arrival listed is at")
	// The first arrival replaced by a second copy of the next one: the list still ends at the cutoff.
	add("an early train left out", step, edit(good, func(a map[string]any) {
		list := arrivalsOf(a)
		list[0] = copyOf(list[1].(map[string]any))
	}), "before the cutoff, but it is not listed")
	add("not JSON", step, "Train arrival data temporarily unavailable. Please try again later.", "the answer is not JSON")
	cases = append(cases, wrong{name: "the call failed", step: step, err: errors.New("boom"), reason: "the call failed: boom"})

	// The route: an express is told from a local only by the feed's route ID, which the answer
	// carries as routeId. A station whose first train is an express and whose second is a local:
	var expressStep auditStep
	var expressGood string
	for i, s := range steps {
		if s.Tag != "audit.arrivals" {
			continue
		}
		listed, err := parseArrivals(*answers.Expected[i].Text)
		if err == nil && len(listed) >= 2 && listed[0].RouteID != nil && strings.HasSuffix(*listed[0].RouteID, "X") && listed[1].RouteID == nil {
			expressStep, expressGood = s, *answers.Expected[i].Text
			break
		}
	}
	if expressGood == "" {
		t.Fatal("no station of A-express lists an express train first and a local second")
	}
	add("express without its route ID", expressStep, edit(expressGood, func(a map[string]any) { delete(arrival(a, 0), "routeId") }), "arrival 0 (")
	add("local shown as express", expressStep, edit(expressGood, func(a map[string]any) { arrival(a, 1)["routeId"] = arrival(a, 0)["routeId"] }), "arrival 1 (")

	north, northGood := find("audit.N", hub)
	_, southGood := find("audit.S", hub)
	add("a southbound train among the northbound", north, edit(northGood, func(a map[string]any) {
		arrival(a, 0)["stopId"] = strings.TrimSuffix(arrival(a, 0)["stopId"].(string), "N") + "S"
	}), "not a N platform")
	add("the other direction's list", north, southGood, "not a N platform")
	add("a northbound train left out", north, edit(northGood, func(a map[string]any) { setArrivals(a, arrivalsOf(a)[1:]) }), "arrivals listed, the raw feeds have")

	findStep, findGood := find("audit.find", hub)
	add("name finds another station", findStep, edit(findGood, func(a map[string]any) {
		for _, s := range a["data"].(map[string]any)["stations"].([]any) {
			s.(map[string]any)["stopIds"] = []any{"101"}
		}
	}), "does not find stop 631")
	add("name finds nothing", findStep, edit(findGood, func(a map[string]any) { a["data"] = nil }), "does not find stop 631")
	transferStep, transferGood := find("audit.transfers", hub)
	add("transfers without the station", transferStep, edit(transferGood, func(a map[string]any) { a["data"].(map[string]any)["connections"] = []any{} }), "stop 631 is not among its own connections")
	add("transfers failing", transferStep, edit(transferGood, func(a map[string]any) { a["status"] = "error" }), `status "error", want success`)
	nearStep, nearGood := find("audit.nearest", hub)
	add("nothing nearby", nearStep, edit(nearGood, func(a map[string]any) { a["data"] = []any{} }), "is not found within 100 m of its own coordinates")
	add("nearest failing", nearStep, edit(nearGood, func(a map[string]any) { a["data"] = nil }), "is not found within 100 m of its own coordinates")
	outageStep, outageGood := find("audit.outage", file.Outages[0].Equipment)
	add("outage not listed", outageStep, edit(outageGood, func(a map[string]any) { a["data"].(map[string]any)["outages"] = []any{} }), "is not found by its station's name")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			audit := newAuditor(file)
			audit.check(tc.step, tc.text, tc.err)
			if len(audit.failures) != 1 || !strings.Contains(audit.failures[0], tc.reason) {
				t.Errorf("failures = %q, want one containing %q", audit.failures, tc.reason)
			}
		})
	}

	// And the unchanged answers pass, one by one.
	for _, pair := range []struct {
		step auditStep
		text string
	}{{step, good}, {expressStep, expressGood}, {north, northGood}, {findStep, findGood}, {transferStep, transferGood}, {nearStep, nearGood}, {outageStep, outageGood}} {
		audit := newAuditor(file)
		audit.check(pair.step, pair.text, nil)
		if len(audit.failures) != 0 {
			t.Errorf("the recorded answer to %s %s fails: %q", pair.step.Tool, pair.step.Args, audit.failures)
		}
	}
}
