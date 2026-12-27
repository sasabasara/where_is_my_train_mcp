// Package feeds is the real-time layer of the server: the eight MTA GTFS-realtime
// protobuf feeds (30-second cache, one shared refresh, stale fallback and the
// protection against snapshots that briefly lose trains), the JSON feeds for
// alerts and elevator/escalator outages, and the background poller.
//
// It is a port of src/services/mtaService.ts and src/services/pollingService.ts.
// Functions keep their TypeScript names and order so the two can be read side by
// side.
//
// # Time
//
// Every time in the state machine is a float64 of Unix milliseconds: the
// JavaScript number that Date.now() returns. A feed without a header timestamp
// has the source time NaN, exactly as Number(undefined) * 1000 is NaN in the
// TypeScript, and every comparison with it is false in both languages.
//
// # Presence
//
// protobufjs left unset optional fields out of the decoded object (undefined),
// so the TypeScript told "unset" from "set to the default". In Go that is the
// nil pointer of the generated struct field. Getters (GetX) return the proto
// default for an unset field and are used here only where that gives the same
// answer as the TypeScript test.
//
// # Concurrency
//
// Node ran this module on one thread, so state could only change at an await.
// Here one mutex (Service.mu) guards all the state those awaits protected. It
// is held for each stretch the TypeScript ran without awaiting and never
// across an upstream request. The TypeScript awaited in three places, and each
// is a point where the lock is released and the world may have moved on:
//
//   - A caller waiting for the refresh (FetchMTAData). It holds nothing; it
//     gets the refresh's result when that is done, or gives up alone.
//   - A feed request of a refresh (fetchAllFeeds). When the answer arrives a
//     retry may have started a later request for the same feed, so the answer
//     is used only if the feed's revision is still this request's.
//   - The feed request of a retry (retryFeed). When the answer arrives a
//     refresh may have started a later request, and the protection may have
//     ended or been replaced, so the answer is used only if the revision is
//     still its own and the protection is still the same one.
//
// Retry timers run on their own goroutines. One that fires just as its
// protection ends finds that out under the lock and does nothing.
//
// Log lines are written while the lock is held, so that they appear in the
// order in which things happened.
package feeds

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/env"
	"whereismytrain/internal/gtfsrt"
	"whereismytrain/internal/jsx"
)

// mtaFeeds is MTA_FEEDS. The order is the order of the merged entity list and
// of feedStatus.failedFeeds / staleFeeds.
var mtaFeeds = []struct{ name, url string }{
	{"nqrw", "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct%2Fgtfs-nqrw"},
	{"1234567s", "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct%2Fgtfs"},
	{"g", "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct%2Fgtfs-g"},
	{"ace", "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct%2Fgtfs-ace"},
	{"bdfm", "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct%2Fgtfs-bdfm"},
	{"jz", "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct%2Fgtfs-jz"},
	{"l", "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct%2Fgtfs-l"},
	{"si", "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct%2Fgtfs-si"},
}

// feedURL is MTA_FEEDS[name].
func feedURL(name string) string {
	for _, f := range mtaFeeds {
		if f.name == name {
			return f.url
		}
	}
	return ""
}

// Milliseconds, as in the TypeScript.
const (
	cacheDurationMs     = 30000 // 30 seconds
	retryDelayMs        = 5000
	protectionMs        = 30000
	silentFallbackAgeMs = 60000
	comparisonAgeMs     = 120000
	maxFeedStalenessMs  = 5 * 60 * 1000
	maxFeedClockSkewMs  = 60000
)

// requestTimeout bounds one upstream request, body included.
const requestTimeout = 10 * time.Second

const userAgent = "whereismytrain-mcp/1.0"

// Data is the combined result of the eight feeds (the TypeScript cachedData).
//
// A *Data and everything reachable from it is shared by all callers and is
// never modified after it is returned: treat it as read-only. Entities are the
// decoded protobuf messages; an optional field the feed did not send is a nil
// pointer, which is what the TypeScript saw as undefined (most trips have no
// schedule_relationship and many vehicles no current_status).
type Data struct {
	// Entity is every usable feed's entities, in mtaFeeds order. Never nil.
	Entity []*gtfsrt.FeedEntity
	// Header is the header of the first usable feed.
	Header     *gtfsrt.FeedHeader
	FeedStatus FeedStatus
}

// FeedStatus says which feeds the data comes from. The slices are never nil.
type FeedStatus struct {
	Successful int `json:"successful"`
	Failed     int `json:"failed"`
	// FailedFeeds have no usable data in Entity.
	FailedFeeds []string `json:"failedFeeds"`
	// StaleFeeds failed on the last refresh; Entity holds their last good data
	// (less than five minutes old).
	StaleFeeds []string `json:"staleFeeds"`
}

// feed is the TypeScript Feed: one accepted or candidate snapshot. Immutable.
type feed struct {
	entity    []*gtfsrt.FeedEntity
	header    *gtfsrt.FeedHeader
	fetchedAt float64
}

// protection holds back a suspicious snapshot (candidate) while the previous
// data keeps being served, until recovery or the deadline.
type protection struct {
	candidate *feed
	counts    *lineCounts
	deadline  float64
	startedAt float64
	timer     *time.Timer
}

// lineKey is a trip's route_id used as a Map key. The TypeScript keyed its
// counts by trip.routeId, which is undefined for a trip without route_id; that
// is a different key from the empty string.
type lineKey struct {
	id  string
	set bool
}

// lineCounts is Map<string, number>: live trips per line, in first-seen order.
type lineCounts = jsx.OMap[lineKey, int]

// refresh is the promise held in the TypeScript inFlight: one run of
// fetchAllFeeds that every waiting caller shares.
type refresh struct {
	done chan struct{} // closed when data and err are set
	data *Data
	err  error
}

// Service owns the feed caches of one server instance. Create it with New; it
// is safe for concurrent use.
type Service struct {
	env *env.Env

	// ctx is the lifetime of upstream requests. They never run on a caller's
	// context: a refresh is shared, so one caller going away must not cancel it.
	ctx    context.Context
	cancel context.CancelFunc

	// mu guards everything below, the module-level state of mtaService.ts.
	mu             sync.Mutex
	closed         bool
	cachedData     *Data
	cacheExpiresAt float64
	inFlight       *refresh
	// Accepted snapshots remain separate from suspicious candidates until recovery or expiry.
	lastGoodFeeds    map[string]*feed
	protections      *jsx.OMap[string, *protection]
	feedErrors       map[string]bool
	revisions        map[string]int
	refreshExpiresAt float64

	alerts  *cachedJSON[*AlertFeed]
	outages *cachedJSON[[]EquipmentOutage]

	// Full elevator/escalator inventory (~700 rows, rarely changes) — cached for a day
	equipmentMu            sync.Mutex
	equipmentListCache     []Equipment
	equipmentListCached    bool
	equipmentListFetchedAt float64
}

// New returns a service with empty caches. Nothing is fetched until the first
// call or StartPolling.
func New(e *env.Env) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		env:           e,
		ctx:           ctx,
		cancel:        cancel,
		lastGoodFeeds: map[string]*feed{},
		protections:   jsx.NewOMap[string, *protection](),
		feedErrors:    map[string]bool{},
		revisions:     map[string]int{},
	}
	s.alerts = newCachedJSON(s, s.loadMTAAlerts)
	s.outages = newCachedJSON(s, s.loadEquipmentOutages)
	return s
}

// Close stops the pending retry timers and aborts upstream requests that are
// in flight. The TypeScript had no equivalent (its timers were unref'ed and
// died with the process); a server shutting down, and tests, call it so that
// nothing fires afterwards. The service must not be used after Close.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	for _, p := range s.protections.Values() {
		if p.timer != nil {
			p.timer.Stop()
		}
	}
	s.mu.Unlock()
	s.cancel()
}

// now is Date.now().
func (s *Service) now() float64 { return float64(s.env.NowMs()) }

func isFinite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

// httpStatusError is `HTTP ${res.status}: ${res.statusText}` for a response
// outside 200-299. Go's Status is "503 Service Unavailable"; statusText is the
// part after the code.
func httpStatusError(res *http.Response) error {
	statusText := strings.TrimPrefix(res.Status, strconv.Itoa(res.StatusCode))
	return fmt.Errorf("HTTP %d: %s", res.StatusCode, strings.TrimPrefix(statusText, " "))
}

// isAbortError reports whether err is the request deadline expiring, which is
// what the TypeScript saw as an AbortError from its 10-second AbortController.
func isAbortError(err error) bool { return errors.Is(err, context.DeadlineExceeded) }

// get performs one upstream GET the way the TypeScript fetch calls did and
// returns the whole body of a 2xx response. ctx carries the deadline.
func (s *Service) get(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	res, err := s.env.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, httpStatusError(res)
	}
	return io.ReadAll(res.Body)
}

// fetchSingleFeed downloads and decodes one feed. It reads no service state
// except the clock, and is called without the lock.
func (s *Service) fetchSingleFeed(url string) (*gtfsrt.FeedMessage, error) {
	// Keep the deadline active while reading the body, not just until headers arrive.
	ctx, cancel := context.WithTimeout(s.ctx, requestTimeout)
	defer cancel()

	decoded, err := func() (*gtfsrt.FeedMessage, error) {
		buffer, err := s.get(ctx, url)
		if err != nil {
			return nil, err
		}

		if len(buffer) == 0 {
			return nil, errors.New("Empty response from feed")
		}

		// Like protobufjs, Unmarshal rejects a message that lacks a required
		// field (header, entity id, ...), and keeps the numeric value of an
		// enum number the schema does not know.
		decoded := &gtfsrt.FeedMessage{}
		if err := proto.Unmarshal(buffer, decoded); err != nil {
			return nil, err
		}

		// The TypeScript also threw 'Invalid feed structure' when the decoded
		// entity list was not an array; a decoded message always has one.
		feedTime := headerTime(decoded.Header)
		now := s.now()
		if isFinite(feedTime) && now-feedTime >= maxFeedStalenessMs {
			return nil, errors.New("Feed timestamp is more than five minutes old")
		}

		if isFinite(feedTime) && feedTime-now > maxFeedClockSkewMs {
			return nil, errors.New("Feed timestamp is more than one minute in the future")
		}

		return decoded, nil
	}()
	if err != nil {
		if isAbortError(err) {
			return nil, errors.New("Feed request timed out after 10 seconds")
		}
		return nil, err
	}
	return decoded, nil
}

// headerTime is Number(header?.timestamp) * 1000: NaN when there is no
// timestamp, and 0 (not NaN) for an explicit timestamp of zero.
func headerTime(header *gtfsrt.FeedHeader) float64 {
	if header == nil || header.Timestamp == nil {
		return math.NaN()
	}
	return float64(*header.Timestamp) * 1000
}

func sourceTime(f *feed) float64 {
	return headerTime(f.header)
}

// tripKey is the same string the TypeScript built: the JSON array
// [routeId, tripId, startDate, startTime] with null for unset fields, or
// "entity:<id>" for an entity without a trip ID (unset or empty).
func tripKey(entity *gtfsrt.FeedEntity) string {
	trip := entity.GetTripUpdate().GetTrip()
	if trip.GetTripId() != "" {
		return string(jsx.MustMarshal([]any{
			stringOrNull(trip.RouteId), trip.GetTripId(), stringOrNull(trip.StartDate), stringOrNull(trip.StartTime),
		}))
	}
	if entity.Id == nil {
		return "entity:undefined"
	}
	return "entity:" + *entity.Id
}

func stringOrNull(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// canceledOrDeleted is ['CANCELED', 'DELETED'].includes(trip?.scheduleRelationship).
// An unset relationship is neither, and so is a number the schema does not know.
func canceledOrDeleted(trip *gtfsrt.TripDescriptor) bool {
	if trip == nil || trip.ScheduleRelationship == nil {
		return false
	}
	switch *trip.ScheduleRelationship {
	case gtfsrt.TripDescriptor_CANCELED, gtfsrt.TripDescriptor_DELETED:
		return true
	}
	return false
}

// stopIs is stop.scheduleRelationship === '<relationship>'. An unset
// relationship equals nothing; in particular it is not SCHEDULED.
func stopIs(stop *gtfsrt.TripUpdate_StopTimeUpdate, relationship gtfsrt.TripUpdate_StopTimeUpdate_ScheduleRelationship) bool {
	return stop.ScheduleRelationship != nil && *stop.ScheduleRelationship == relationship
}

func tripCounts(f *feed, now float64) *lineCounts {
	counts := jsx.NewOMap[lineKey, int]()
	seen := map[string]bool{}
	for _, entity := range f.entity {
		update := entity.GetTripUpdate()
		trip := update.GetTrip()
		if trip == nil || entity.GetIsDeleted() || canceledOrDeleted(trip) {
			continue
		}
		// Number(stop.arrival?.time) and Number(stop.departure?.time), keeping
		// the finite ones: a time is counted when it is set, even if it is 0.
		latest, hasTimes := math.Inf(-1), false
		for _, stop := range update.GetStopTimeUpdate() {
			for _, event := range []*gtfsrt.TripUpdate_StopTimeEvent{stop.Arrival, stop.Departure} {
				if event != nil && event.Time != nil {
					latest, hasTimes = math.Max(latest, float64(*event.Time)), true
				}
			}
		}
		if hasTimes && latest*1000 <= now {
			continue
		}
		key := tripKey(entity)
		if seen[key] {
			continue
		}
		seen[key] = true
		line := lineKey{id: trip.GetRouteId(), set: trip.RouteId != nil}
		counts.Set(line, counts.GetOr(line, 0)+1)
	}
	return counts
}

func suspiciousDrop(before, after *lineCounts) bool {
	total := func(counts *lineCounts) int {
		sum := 0
		for _, n := range counts.Values() {
			sum += n
		}
		return sum
	}
	previous, next := total(before), total(after)
	if previous-next >= 10 && float64(next) <= float64(previous)*0.85 {
		return true
	}
	for _, line := range before.Keys() {
		count, _ := before.Get(line)
		if count-after.GetOr(line, 0) >= 5 && float64(after.GetOr(line, 0)) <= float64(count)*0.5 {
			return true
		}
	}
	return false
}

// Carry explicit withdrawals into the fallback, without merging ordinary predictions
// from two snapshots. Missing entities alone are not cancellation instructions.
//
// The result shares the untouched entities with previous. An entity that gets
// a withdrawal marker is cloned first: previous may already be visible to
// readers, and published messages are never modified.
func applyWithdrawals(previous, incoming *feed) *feed {
	// TripDescriptor may omit route_id/start_date. Match the supplied identity fields,
	// but never apply an underspecified update to several distinct trip instances.
	byTripID := map[string][]*gtfsrt.FeedEntity{}
	for _, entity := range previous.entity {
		if id := entity.GetTripUpdate().GetTrip().GetTripId(); id != "" {
			byTripID[id] = append(byTripID[id], entity)
		}
	}
	// !trip[field] || !prior[field] || trip[field] === prior[field]: an unset
	// field and an empty one both count as not supplied.
	sameOrOmitted := func(a, b string) bool { return a == "" || b == "" || a == b }
	updates := map[*gtfsrt.FeedEntity]*gtfsrt.FeedEntity{}
	for _, entity := range incoming.entity {
		trip := entity.GetTripUpdate().GetTrip()
		if trip.GetTripId() == "" {
			continue
		}
		var matches []*gtfsrt.FeedEntity
		for _, previousEntity := range byTripID[trip.GetTripId()] {
			prior := previousEntity.GetTripUpdate().GetTrip()
			if sameOrOmitted(trip.GetRouteId(), prior.GetRouteId()) &&
				sameOrOmitted(trip.GetStartDate(), prior.GetStartDate()) &&
				sameOrOmitted(trip.GetStartTime(), prior.GetStartTime()) {
				matches = append(matches, previousEntity)
			}
		}
		if len(matches) == 1 {
			updates[matches[0]] = entity
		}
	}
	deletedIDs := map[string]bool{}
	for _, e := range incoming.entity {
		if e.GetIsDeleted() && e.Id != nil {
			deletedIDs[*e.Id] = true
		}
	}

	type stopUpdate = gtfsrt.TripUpdate_StopTimeUpdate
	isWithdrawal := func(s *stopUpdate) bool {
		return stopIs(s, gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED) || stopIs(s, gtfsrt.TripUpdate_StopTimeUpdate_NO_DATA)
	}
	sameStop := func(a, b *stopUpdate) bool {
		if a.StopSequence != nil && b.StopSequence != nil {
			return *a.StopSequence == *b.StopSequence
		}
		return a.StopId != nil && b.StopId != nil && *a.StopId == *b.StopId
	}

	entities := make([]*gtfsrt.FeedEntity, 0, len(previous.entity))
	for _, entity := range previous.entity {
		newer := updates[entity] // nil when the incoming feed has no update for this trip
		if (entity.Id != nil && deletedIDs[*entity.Id]) || newer.GetIsDeleted() ||
			canceledOrDeleted(newer.GetTripUpdate().GetTrip()) {
			continue
		}
		incomingStops := newer.GetTripUpdate().GetStopTimeUpdate()
		if !slices.ContainsFunc(incomingStops, isWithdrawal) || entity.TripUpdate == nil {
			entities = append(entities, entity)
			continue
		}
		stops := entity.TripUpdate.StopTimeUpdate
		marked := proto.Clone(entity).(*gtfsrt.FeedEntity)
		for index, stop := range stops {
			noData := false
			for _, update := range incomingStops {
				// Sequence numbers also locate markers absent from the cached stop list.
				var position int
				if update.StopSequence != nil && stop.StopSequence != nil {
					position = cmp.Compare(*update.StopSequence, *stop.StopSequence)
				} else if at := slices.IndexFunc(stops, func(s *stopUpdate) bool { return sameStop(s, update) }); at < 0 {
					position = 1
				} else {
					position = cmp.Compare(at, index)
				}
				if position > 0 {
					continue
				}
				if stopIs(update, gtfsrt.TripUpdate_StopTimeUpdate_NO_DATA) {
					noData = true
				} else if !stopIs(update, gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED) && (update.Arrival != nil || update.Departure != nil) {
					noData = false
				}
			}
			explicit := slices.IndexFunc(incomingStops, func(s *stopUpdate) bool { return sameStop(s, stop) })
			if explicit >= 0 && stopIs(incomingStops[explicit], gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED) {
				marked.TripUpdate.StopTimeUpdate[index].ScheduleRelationship = gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED.Enum()
			} else if noData {
				// NO_DATA propagates to subsequent stops; SKIPPED does not stop propagation.
				marked.TripUpdate.StopTimeUpdate[index].ScheduleRelationship = gtfsrt.TripUpdate_StopTimeUpdate_NO_DATA.Enum()
			}
		}
		entities = append(entities, marked)
	}
	return &feed{entity: entities, header: previous.header, fetchedAt: previous.fetchedAt}
}

// logProtection writes {"event":"feed_<event>","feed":<feed>, ...details} with
// the details in the given order (key, value, key, value, ...).
func (s *Service) logProtection(event, feed string, details ...any) {
	line := jsx.NewObject().Set("event", "feed_"+event).Set("feed", feed)
	for i := 0; i+1 < len(details); i += 2 {
		line.Set(details[i].(string), details[i+1])
	}
	s.env.Log.Event(line)
}

// countsObject is Object.fromEntries(counts): integer-like line names first in
// ascending order, then the others in first-seen order. A trip without
// route_id was counted under the key undefined, which becomes "undefined".
func countsObject(counts *lineCounts) *jsx.Object {
	object := jsx.NewObject()
	counts.Each(func(line lineKey, n int) {
		if line.set {
			object.Set(line.id, n)
		} else {
			object.Set("undefined", n)
		}
	})
	return object
}

// The functions from here to rebuildCache read and change the service state:
// the caller holds s.mu.

func (s *Service) acceptFeed(name string, f *feed) {
	if p, ok := s.protections.Get(name); ok && p.timer != nil {
		p.timer.Stop()
	}
	s.protections.Delete(name)
	s.lastGoodFeeds[name] = f
}

func (s *Service) expireProtections(now float64) {
	for _, name := range s.protections.Keys() {
		p, _ := s.protections.Get(name)
		if now < p.deadline {
			continue
		}
		s.logProtection("protection_expired", name, "heldForMs", now-p.startedAt,
			"sourceAgeMs", now-p.candidate.fetchedAt)
		s.acceptFeed(name, p.candidate)
	}
}

func (s *Service) selectFeed(name string, decoded *gtfsrt.FeedMessage) {
	now := s.now()
	timestamp := headerTime(decoded.Header)
	candidate := &feed{entity: decoded.Entity, header: decoded.Header, fetchedAt: now}
	if isFinite(timestamp) {
		candidate.fetchedAt = math.Min(now, timestamp)
	}
	previous := s.lastGoodFeeds[name]
	p, protected := s.protections.Get(name)
	// Source timestamps, as well as request revisions, prevent out-of-order replacement.
	if previous != nil {
		reference := previous
		if protected {
			reference = p.candidate
		}
		if sourceTime(candidate) < sourceTime(reference) {
			return
		}
	}
	delete(s.feedErrors, name)
	if protected {
		newerVersion := sourceTime(candidate) > sourceTime(p.candidate)
		p.candidate = candidate
		s.lastGoodFeeds[name] = applyWithdrawals(previous, candidate)
		if now >= p.deadline {
			s.expireProtections(now)
		} else if newerVersion && !suspiciousDrop(p.counts, tripCounts(candidate, now)) {
			s.logProtection("recovered", name, "heldForMs", now-p.startedAt,
				"sourceAgeMs", now-candidate.fetchedAt)
			s.acceptFeed(name, candidate)
		}
		return
	}
	var before *lineCounts
	if previous != nil {
		before = tripCounts(previous, now)
	}
	after := tripCounts(candidate, now)
	if previous != nil && now-previous.fetchedAt < comparisonAgeMs && suspiciousDrop(before, after) {
		canProtect := isFinite(sourceTime(previous)) && now-sourceTime(previous) < silentFallbackAgeMs
		s.logProtection("drop_detected", name, "before", countsObject(before), "after", countsObject(after),
			"protected", canProtect, "sourceAgeMs", now-previous.fetchedAt)
		if canProtect {
			pending := &protection{candidate: candidate, counts: before, startedAt: now,
				deadline: math.Min(now+protectionMs, sourceTime(previous)+silentFallbackAgeMs)}
			s.lastGoodFeeds[name] = applyWithdrawals(previous, candidate)
			s.protections.Set(name, pending)
			if !s.closed {
				// The timer runs retryFeed on its own goroutine. If it fires
				// just as the protection ends, Stop comes too late and
				// retryFeed's first check turns it away.
				pending.timer = time.AfterFunc(retryDelayMs*time.Millisecond, func() { s.retryFeed(name, pending) })
			}
			return
		}
	}
	s.acceptFeed(name, candidate)
}

// retryFeed is the one background recheck of a protected feed, five seconds
// after the drop was seen.
func (s *Service) retryFeed(name string, p *protection) {
	s.mu.Lock()
	if current, _ := s.protections.Get(name); s.closed || current != p || s.now() >= p.deadline {
		s.mu.Unlock()
		return
	}
	s.revisions[name]++
	revision := s.revisions[name]
	s.mu.Unlock()

	decoded, err := s.fetchSingleFeed(feedURL(name))

	// While the request was out, a regular refresh may have started (it bumps
	// the revision and owns the feed from then on), and the protection may
	// have ended or been replaced by a new one. Either makes this result void.
	s.mu.Lock()
	defer s.mu.Unlock()
	superseded := func() bool {
		current, _ := s.protections.Get(name)
		return s.revisions[name] != revision || current != p
	}
	if err == nil {
		if superseded() {
			return
		}
		s.selectFeed(name, decoded)
		if s.protections.Has(name) {
			s.logProtection("retry_short", name, "sourceAgeMs", s.now()-p.candidate.fetchedAt)
		}
		// Publish recovery immediately, without extending the other feeds' TTL.
		if _, err = s.rebuildCache(); err == nil {
			return
		}
		// In the TypeScript a throw from rebuildCache lands in the same catch
		// block as a failed request; carry on there.
	}
	if superseded() {
		return
	}
	s.logProtection("retry_failed", name)
	// The original candidate is valid: a failed recheck must not extend protection.
	if _, err := s.rebuildCache(); err != nil {
		s.env.Log.ErrLine("Background feed retry failed for " + name)
	}
}

// FetchMTAData is fetchMTAData. All eight feeds share a 30-second cache and one
// in-flight refresh. Suspicious drops get one background retry while recent
// accepted predictions remain available.
//
// While a refresh is in flight every caller that needs one waits for that same
// refresh and gets its result or its error. ctx only bounds this caller's wait:
// when it is done the call returns ctx.Err() and the refresh carries on for the
// others. The error "All MTA real-time feeds unavailable" means no feed has
// usable data.
func (s *Service) FetchMTAData(ctx context.Context, forceRefresh bool) (*Data, error) {
	s.mu.Lock()
	now := s.now()
	if slices.ContainsFunc(s.protections.Values(), func(p *protection) bool { return now >= p.deadline }) {
		// After a long idle period the entire cache can be expired. Do not throw while
		// rebuilding it before giving the upstream feeds a chance to recover.
		if now < s.cacheExpiresAt {
			if _, err := s.rebuildCache(); err != nil {
				s.mu.Unlock()
				return nil, err
			}
		} else {
			s.expireProtections(now)
		}
	}
	if !forceRefresh && s.cachedData != nil && now < s.cacheExpiresAt {
		data := s.cachedData
		s.mu.Unlock()
		return data, nil
	}
	r := s.inFlight
	if r == nil {
		r = s.fetchAllFeeds()
	}
	s.mu.Unlock()

	select {
	case <-r.done:
		return r.data, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fetchAllFeeds starts one refresh of all eight feeds and returns its handle.
// The caller holds s.mu, so claiming the in-flight slot and the eight request
// revisions happens in one step, as the synchronous start of the TypeScript
// async function did.
func (s *Service) fetchAllFeeds() *refresh {
	r := &refresh{done: make(chan struct{})}
	s.inFlight = r
	revisions := make([]int, len(mtaFeeds))
	for i, f := range mtaFeeds {
		s.revisions[f.name]++
		revisions[i] = s.revisions[f.name]
	}

	go func() {
		var wg sync.WaitGroup
		for i, f := range mtaFeeds {
			wg.Go(func() {
				decoded, err := s.fetchSingleFeed(f.url)

				// A retry that started after this request has taken the feed over.
				s.mu.Lock()
				defer s.mu.Unlock()
				if err == nil {
					if s.revisions[f.name] == revisions[i] {
						s.selectFeed(f.name, decoded)
					}
					return
				}
				if s.revisions[f.name] != revisions[i] {
					return
				}
				s.feedErrors[f.name] = true
				s.env.Log.ErrLine(fmt.Sprintf("Failed to fetch feed %s: %s", f.name, err))
			})
		}
		wg.Wait()

		s.mu.Lock()
		s.refreshExpiresAt = s.now() + cacheDurationMs
		r.data, r.err = s.rebuildCache()
		s.inFlight = nil
		s.mu.Unlock()
		close(r.done)
	}()
	return r
}

// rebuildCache publishes a new *Data from the accepted snapshots. It returns
// the error "All MTA real-time feeds unavailable", and leaves the published
// data alone, when no feed is usable.
func (s *Service) rebuildCache() (*Data, error) {
	now := s.now()
	s.expireProtections(now)
	expiresAt := s.refreshExpiresAt
	combinedData := &Data{
		Entity:     []*gtfsrt.FeedEntity{},
		FeedStatus: FeedStatus{FailedFeeds: []string{}, StaleFeeds: []string{}},
	}
	for _, f := range mtaFeeds {
		name := f.name
		feed := s.lastGoodFeeds[name]
		usable := feed != nil && now-feed.fetchedAt < maxFeedStalenessMs
		if s.feedErrors[name] || !usable {
			combinedData.FeedStatus.Failed++
			if usable {
				combinedData.FeedStatus.StaleFeeds = append(combinedData.FeedStatus.StaleFeeds, name)
			} else {
				combinedData.FeedStatus.FailedFeeds = append(combinedData.FeedStatus.FailedFeeds, name)
			}
		} else {
			combinedData.FeedStatus.Successful++
		}
		if usable {
			expiresAt = math.Min(expiresAt, feed.fetchedAt+maxFeedStalenessMs)
			combinedData.Entity = append(combinedData.Entity, feed.entity...)
			if combinedData.Header == nil {
				combinedData.Header = feed.header
			}
		}
	}
	if len(combinedData.FeedStatus.FailedFeeds) == len(mtaFeeds) {
		return nil, errors.New("All MTA real-time feeds unavailable")
	}
	// The result is shared by every caller. With no spare capacity, a caller
	// that appends to one of its lists gets a copy instead of writing into it.
	combinedData.Entity = slices.Clip(combinedData.Entity)
	combinedData.FeedStatus.FailedFeeds = slices.Clip(combinedData.FeedStatus.FailedFeeds)
	combinedData.FeedStatus.StaleFeeds = slices.Clip(combinedData.FeedStatus.StaleFeeds)
	s.cachedData = combinedData
	s.cacheExpiresAt = expiresAt
	return combinedData, nil
}
