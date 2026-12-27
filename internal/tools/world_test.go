package tools

// Test scaffolding: a whole server stack (stations, feeds, alerts, handlers)
// on a fixed clock, with upstream answered from memory. The TypeScript tests
// replaced fetchMTAData & co. with canned values; here the same values are
// served as the MTA would serve them (protobuf feeds, JSON), so the handlers
// are tested on what the real feed layer hands them.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/alerts"
	"whereismytrain/internal/env"
	"whereismytrain/internal/feeds"
	"whereismytrain/internal/gtfsrt"
	"whereismytrain/internal/stations"
)

const mtaBase = "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/"

// The upstream URLs, as in src/services/mtaService.ts.
var (
	feedNames = []string{"nqrw", "1234567s", "g", "ace", "bdfm", "jz", "l", "si"}
	feedURLs  = map[string]string{
		"nqrw":     mtaBase + "nyct%2Fgtfs-nqrw",
		"1234567s": mtaBase + "nyct%2Fgtfs",
		"g":        mtaBase + "nyct%2Fgtfs-g",
		"ace":      mtaBase + "nyct%2Fgtfs-ace",
		"bdfm":     mtaBase + "nyct%2Fgtfs-bdfm",
		"jz":       mtaBase + "nyct%2Fgtfs-jz",
		"l":        mtaBase + "nyct%2Fgtfs-l",
		"si":       mtaBase + "nyct%2Fgtfs-si",
	}
)

const (
	alertsURL    = mtaBase + "camsys%2Fsubway-alerts.json"
	outagesURL   = mtaBase + "nyct%2Fnyct_ene.json"
	equipmentURL = mtaBase + "nyct%2Fnyct_ene_equipments.json"
	stationsURL  = "https://data.ny.gov/resource/39hk-dx4f.json?$limit=5000"
	gtfsURL      = "https://rrgtfsfeeds.s3.amazonaws.com/gtfs_subway.zip"
)

// upstream answers HTTP requests from memory. A URL without a reply is a
// failed request.
type upstream struct {
	mu       sync.Mutex
	replies  map[string]reply
	requests []string
}

type reply struct {
	status int
	body   []byte
}

func (u *upstream) set(url string, status int, body []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.replies[url] = reply{status, body}
}

// requested returns how often url was asked for.
func (u *upstream) requested(url string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, r := range u.requests {
		if r == url {
			n++
		}
	}
	return n
}

func (u *upstream) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	url := req.URL.String()
	u.mu.Lock()
	u.requests = append(u.requests, url)
	r, ok := u.replies[url]
	u.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no reply set for %s", url)
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", r.status, http.StatusText(r.status)),
		StatusCode:    r.status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{},
		Body:          io.NopCloser(bytes.NewReader(r.body)),
		ContentLength: int64(len(r.body)),
		Request:       req,
	}, nil
}

// logSink collects what the server logs.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logSink) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	text := strings.TrimSuffix(l.buf.String(), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// world is one server under test.
type world struct {
	t        *testing.T
	nowMs    atomic.Int64
	upstream *upstream
	out, err *logSink
	env      *env.Env
	stations *stations.Service
	feeds    *feeds.Service
	alerts   *alerts.Service
	handlers *Handlers
}

// newWorld builds a server whose clock stands at nowMs. Nothing is loaded and
// upstream has no replies yet.
func newWorld(t *testing.T, nowMs int64) *world {
	t.Helper()
	w := &world{t: t, upstream: &upstream{replies: map[string]reply{}}, out: &logSink{}, err: &logSink{}}
	w.nowMs.Store(nowMs)
	w.env = &env.Env{
		Now:      func() time.Time { return time.UnixMilli(w.nowMs.Load()) },
		HTTP:     &http.Client{Transport: w.upstream},
		CacheDir: t.TempDir(),
		Log:      env.NewLogger(w.out, w.err),
	}
	w.stations = stations.New(w.env)
	w.feeds = feeds.New(w.env)
	t.Cleanup(w.feeds.Close)
	w.alerts = alerts.New(w.env, w.feeds, w.stations)
	w.handlers = New(Deps{Env: w.env, Stations: w.stations, Feeds: w.feeds, Alerts: w.alerts})
	return w
}

func (w *world) now() int64 { return w.nowMs.Load() }

// advance moves the clock forward.
func (w *world) advance(d time.Duration) { w.nowMs.Add(d.Milliseconds()) }

// feedBytes encodes entities as one GTFS-realtime feed stamped with the
// world's time. Entities without an ID get one (the field is required).
func (w *world) feedBytes(entities []*gtfsrt.FeedEntity) []byte {
	w.t.Helper()
	for i, entity := range entities {
		if entity.Id == nil {
			entity.Id = proto.String(fmt.Sprintf("e%d", i+1))
		}
	}
	message := &gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{
			GtfsRealtimeVersion: proto.String("1.0"),
			Timestamp:           proto.Uint64(uint64(w.now() / 1000)),
		},
		Entity: entities,
	}
	body, err := proto.Marshal(message)
	if err != nil {
		w.t.Fatalf("encode feed: %v", err)
	}
	return body
}

// serveFeeds makes the eight feeds answer: every entity is in the first feed
// (nqrw) and the others are empty, except the feeds named in down, which
// answer 503.
func (w *world) serveFeeds(entities []*gtfsrt.FeedEntity, down ...string) {
	w.t.Helper()
	for i, name := range feedNames {
		switch {
		case slices.Contains(down, name):
			w.upstream.set(feedURLs[name], 503, nil)
		case i == 0:
			w.upstream.set(feedURLs[name], 200, w.feedBytes(entities))
		default:
			w.upstream.set(feedURLs[name], 200, w.feedBytes(nil))
		}
	}
}

// serveFeed makes one feed answer with these entities.
func (w *world) serveFeed(name string, entities ...*gtfsrt.FeedEntity) {
	w.t.Helper()
	w.upstream.set(feedURLs[name], 200, w.feedBytes(entities))
}

// serveJSON makes url answer with value as JSON (raw bytes are sent as they are).
func (w *world) serveJSON(url string, value any) {
	w.t.Helper()
	body, isRaw := value.([]byte)
	if !isRaw {
		var err error
		if body, err = json.Marshal(value); err != nil {
			w.t.Fatalf("encode %s: %v", url, err)
		}
	}
	w.upstream.set(url, 200, body)
}

// answer is a parsed tool answer.
type answer struct {
	Text    string
	IsError bool
	// Status, Data, Message and Metadata are the fields of the response.
	Status   string
	Data     any
	Message  string
	Metadata map[string]any
}

// call runs a tool and parses its answer; args is a JSON text or any value
// that marshals to the arguments object.
func (w *world) call(tool string, args any) answer {
	w.t.Helper()
	result, err := w.callErr(tool, args)
	if err != nil {
		w.t.Fatalf("%s %v: Call returned error %v", tool, args, err)
	}
	return parseAnswer(w.t, result)
}

// callErr runs a tool and returns what Call returned.
func (w *world) callErr(tool string, args any) (Result, error) {
	w.t.Helper()
	var raw json.RawMessage
	switch a := args.(type) {
	case nil:
		raw = json.RawMessage("{}")
	case string:
		raw = json.RawMessage(a)
	default:
		var err error
		if raw, err = json.Marshal(a); err != nil {
			w.t.Fatalf("encode arguments: %v", err)
		}
	}
	return w.handlers.Call(context.Background(), tool, raw)
}

func parseAnswer(t *testing.T, result Result) answer {
	t.Helper()
	var parsed struct {
		Status   string         `json:"status"`
		Data     any            `json:"data"`
		Message  string         `json:"message"`
		Metadata map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(result.Text), &parsed); err != nil {
		t.Fatalf("answer is not JSON: %v\n%s", err, result.Text)
	}
	return answer{Text: result.Text, IsError: result.IsError, Status: parsed.Status, Data: parsed.Data, Message: parsed.Message, Metadata: parsed.Metadata}
}

// obj and list are JSON literals for expectations.
type (
	obj  = map[string]any
	list = []any
)

// at walks a parsed JSON value: a string steps into an object, an int into a
// list. A missing step gives missingValue.
func at(v any, path ...any) any {
	for _, step := range path {
		switch key := step.(type) {
		case string:
			object, ok := v.(map[string]any)
			if !ok {
				return missingValue
			}
			if v, ok = object[key]; !ok {
				return missingValue
			}
		case int:
			items, ok := v.([]any)
			if !ok || key < 0 || key >= len(items) {
				return missingValue
			}
			v = items[key]
		default:
			panic(fmt.Sprintf("at: bad step %v", step))
		}
	}
	return v
}

type missing_ struct{}

// missingValue is what at returns for a key that is not there (undefined).
var missingValue = missing_{}

// items is a JSON list as a slice; anything else is a test failure.
func items(t *testing.T, v any) []any {
	t.Helper()
	l, ok := v.([]any)
	if !ok {
		t.Fatalf("not a list: %#v", v)
	}
	return l
}

// pluck is list.map(item => item[key...]).
func pluck(t *testing.T, v any, path ...any) []any {
	t.Helper()
	out := []any{}
	for _, item := range items(t, v) {
		out = append(out, at(item, path...))
	}
	return out
}

// strs turns a list of JSON strings into a []string.
func strs(t *testing.T, v any) []string {
	t.Helper()
	out := []string{}
	for _, item := range items(t, v) {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("not a string: %#v", item)
		}
		out = append(out, s)
	}
	return out
}

func sorted(values []string) []string {
	out := slices.Clone(values)
	slices.Sort(out)
	return out
}

// norm makes expectation literals comparable with parsed JSON: ints become
// float64, []string becomes []any.
func norm(v any) any {
	switch x := v.(type) {
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = norm(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = norm(item)
		}
		return out
	}
	return v
}

// equal is expect(got).toEqual(want).
func equal(t *testing.T, got, want any) {
	t.Helper()
	if want = norm(want); !reflect.DeepEqual(norm(got), want) {
		t.Errorf("got  %s\nwant %s", show(got), show(want))
	}
}

// match is expect(got).toMatchObject(want): objects may have more keys than
// want, lists must have the same length, everything else must be equal.
func match(t *testing.T, got, want any) {
	t.Helper()
	if where := mismatch(norm(got), norm(want), "$"); where != "" {
		t.Errorf("%s\ngot  %s\nwant %s", where, show(got), show(want))
	}
}

func mismatch(got, want any, path string) string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return path + ": not an object"
		}
		for key, value := range w {
			item, ok := g[key]
			if !ok {
				return path + "." + key + ": missing"
			}
			if where := mismatch(item, value, path+"."+key); where != "" {
				return where
			}
		}
		return ""
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return path + ": not a list of the same length"
		}
		for i := range w {
			if where := mismatch(g[i], w[i], fmt.Sprintf("%s[%d]", path, i)); where != "" {
				return where
			}
		}
		return ""
	}
	if !reflect.DeepEqual(got, want) {
		return path + ": differs"
	}
	return ""
}

func show(v any) string {
	if _, isMissing := v.(missing_); isMissing {
		return "undefined"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%#v", v)
	}
	return string(b)
}

// fixture reads a file of testdata/fixtures.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// fixtureJSON reads a JSON fixture into v.
func fixtureJSON(t *testing.T, name string, v any) {
	t.Helper()
	if err := json.Unmarshal(fixture(t, name), v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// Feed entities, built as the TypeScript tests build them.

// stopAt is one stop of a trip: a platform and the predicted arrival in
// minutes from the world's time.
type stopAt struct {
	stopID  string
	minutes float64
}

// feedBuilder makes entities with times relative to nowMs.
type feedBuilder struct{ nowMs int64 }

// inMinutes is the Unix time m minutes from now, in seconds.
func (b feedBuilder) inMinutes(m float64) int64 {
	return int64(math.Floor((float64(b.nowMs) + m*60000) / 1000))
}

// stops makes a trip update with these stops.
func (b feedBuilder) stops(routeID, tripID string, stops ...stopAt) *gtfsrt.FeedEntity {
	trip := &gtfsrt.TripDescriptor{RouteId: proto.String(routeID)}
	if tripID != "" {
		trip.TripId = proto.String(tripID)
	}
	update := &gtfsrt.TripUpdate{Trip: trip}
	for _, s := range stops {
		update.StopTimeUpdate = append(update.StopTimeUpdate, &gtfsrt.TripUpdate_StopTimeUpdate{
			StopId:  proto.String(s.stopID),
			Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Time: proto.Int64(b.inMinutes(s.minutes))},
		})
	}
	return &gtfsrt.FeedEntity{TripUpdate: update}
}

// tripTo is a trip that stops at stopID in so many minutes and ends at terminal 20 minutes later.
func (b feedBuilder) tripTo(routeID, tripID, stopID string, minutes float64, terminal string) *gtfsrt.FeedEntity {
	return b.stops(routeID, tripID, stopAt{stopID, minutes}, stopAt{terminal, minutes + 20})
}

// trip ends at a stop outside every fixture complex, so each trip yields one arrival.
func (b feedBuilder) trip(routeID, tripID, stopID string, minutes float64) *gtfsrt.FeedEntity {
	return b.tripTo(routeID, tripID, stopID, minutes, "999N")
}

// run is a train and the station stops left on its trip; assigned says
// whether the MTA has dispatched it.
func (b feedBuilder) run(routeID, tripID string, assigned bool, stops ...stopAt) *gtfsrt.FeedEntity {
	entity := b.stops(routeID, tripID, stops...)
	assign(entity, assigned)
	return entity
}

// assign sets the NYCT is_assigned flag of a trip.
func assign(entity *gtfsrt.FeedEntity, assigned bool) {
	proto.SetExtension(entity.TripUpdate.Trip, gtfsrt.E_NyctTripDescriptor, &gtfsrt.NyctTripDescriptor{IsAssigned: proto.Bool(assigned)})
}

// vehicle is a vehicle report for a trip: at stopID, with stop sequence 12,
// reported 20 seconds ago, changed by the options.
func (b feedBuilder) vehicle(tripID, stopID string, options ...func(*gtfsrt.VehiclePosition)) *gtfsrt.FeedEntity {
	v := &gtfsrt.VehiclePosition{
		Trip:                &gtfsrt.TripDescriptor{TripId: proto.String(tripID)},
		StopId:              proto.String(stopID),
		CurrentStopSequence: proto.Uint32(12),
		Timestamp:           proto.Uint64(uint64(b.secondsAgo(20))),
	}
	for _, option := range options {
		option(v)
	}
	return &gtfsrt.FeedEntity{Vehicle: v}
}

// secondsAgo is the Unix time s seconds before now, in seconds.
func (b feedBuilder) secondsAgo(s float64) int64 {
	return int64(math.Floor((float64(b.nowMs) - s*1000) / 1000))
}

func status(s gtfsrt.VehiclePosition_VehicleStopStatus) func(*gtfsrt.VehiclePosition) {
	return func(v *gtfsrt.VehiclePosition) { v.CurrentStatus = s.Enum() }
}

func reportedAt(unixSeconds int64) func(*gtfsrt.VehiclePosition) {
	return func(v *gtfsrt.VehiclePosition) { v.Timestamp = proto.Uint64(uint64(unixSeconds)) }
}

func noStopSequence(v *gtfsrt.VehiclePosition) { v.CurrentStopSequence = nil }

// stopIDs lists every stop ID the entities mention.
func stopIDs(entities []*gtfsrt.FeedEntity) []string {
	var ids []string
	for _, entity := range entities {
		for _, update := range entity.GetTripUpdate().GetStopTimeUpdate() {
			if update.StopId != nil {
				ids = append(ids, *update.StopId)
			}
		}
		if v := entity.GetVehicle(); v != nil && v.StopId != nil {
			ids = append(ids, *v.StopId)
		}
	}
	return ids
}
