// Package stations is the static-data side of the server: the GTFS files
// (stops, transfers, routes), station name matching, and the MTA station list
// (complexes, platform direction labels, accessibility, daytime routes).
//
// It is the port of src/services/stationService.ts, stationInfoService.ts,
// gtfsManager.ts, src/utils/csvParser.ts and calculateDistance from
// src/utils/index.ts. What those modules kept in module-level variables lives
// in a Service.
//
// Requests are served on many goroutines. Loaded data is never changed in
// place: every load builds a new snapshot and swaps it in, so a caller may
// keep using the slices and *StationInfo values it was given. They are shared
// and must not be modified.
package stations

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"whereismytrain/internal/env"
	"whereismytrain/internal/jsx"
)

// The disk cache refreshes weekly; checking daily keeps long-lived Railway processes current
const (
	refreshIntervalMs   = 24 * 60 * 60 * 1000
	retryAfterFailureMs = 5 * 60 * 1000
)

// ErrGTFSLoadFailed is the error of EnsureDataLoaded when there is no GTFS
// data at all: the first load failed.
var ErrGTFSLoadFailed = errors.New("GTFS data loading failed")

// Service holds the loaded static data of one server.
type Service struct {
	env *env.Env

	// getGTFSData is GTFSManager.getGTFSData; tests replace it.
	getGTFSData func(ctx context.Context) (*gtfsData, error)

	// Static GTFS (stationService.ts)
	gtfs          atomic.Pointer[gtfsSnapshot]
	mu            sync.Mutex // guards the fields below
	lastLoadedAt  int64
	lastAttemptAt int64
	loading       *inflight

	// Station list (stationInfoService.ts)
	stations     atomic.Pointer[stationSnapshot]
	infoMu       sync.Mutex // guards the fields below
	infoLoadedAt float64    // a JavaScript number: it comes from the cache file
	infoLoading  *inflight
}

// inflight is a load in progress that every caller of Ensure...Loaded waits
// for (the shared promise of the TypeScript).
type inflight struct {
	done chan struct{}
	err  error
}

// gtfsSnapshot is one loaded set of GTFS files. It is immutable.
type gtfsSnapshot struct {
	stops     []Stop
	transfers []Transfer
	routes    []Route
	stopsByID map[string]*Stop
	// noStopName: stops.txt has no stop_name column, so getStopName falls back to the ID
	noStopName bool
	index      *stopIndex
}

var emptyGTFS = &gtfsSnapshot{stopsByID: map[string]*Stop{}, index: &stopIndex{}}

func newGTFSSnapshot(data *gtfsData) *gtfsSnapshot {
	snapshot := &gtfsSnapshot{
		stops:      data.stops,
		transfers:  data.transfers,
		routes:     data.routes,
		stopsByID:  make(map[string]*Stop, len(data.stops)),
		noStopName: data.noStopName,
		index:      newStopIndex(data.stops),
	}
	if !data.noStopID {
		for i := range data.stops {
			snapshot.stopsByID[data.stops[i].StopID] = &data.stops[i] // a repeated ID keeps its last row
		}
	}
	return snapshot
}

// New returns a Service with nothing loaded. e supplies the clock, the HTTP
// client, the cache directory and the log; all four must be set.
func New(e *env.Env) *Service {
	s := &Service{env: e}
	s.getGTFSData = gtfsManager{env: e}.getGTFSData
	return s
}

func (s *Service) gtfsData() *gtfsSnapshot {
	if snapshot := s.gtfs.Load(); snapshot != nil {
		return snapshot
	}
	return emptyGTFS
}

// EnsureDataLoaded is ensureDataLoaded: load static GTFS (stops, transfers,
// routes) once, refresh daily. Concurrent callers share one load. If a refresh
// fails, previously loaded data keeps being served (and the next attempt waits
// five minutes); only a first load failure returns an error, ErrGTFSLoadFailed.
//
// A caller waits for the load in flight, as in the TypeScript, also when older
// data is already there. The load itself does not stop when ctx is cancelled,
// because other callers share it; the cancelled caller alone returns ctx.Err().
func (s *Service) EnsureDataLoaded(ctx context.Context) error {
	s.mu.Lock()
	now := s.env.NowMs()
	if s.lastLoadedAt > 0 && now-s.lastLoadedAt < refreshIntervalMs {
		s.mu.Unlock()
		return nil
	}
	if s.lastLoadedAt > 0 && now-s.lastAttemptAt < retryAfterFailureMs {
		s.mu.Unlock()
		return nil
	}

	call := s.loading
	if call == nil {
		call = &inflight{done: make(chan struct{})}
		s.loading = call
		isRefresh := s.lastLoadedAt > 0
		s.lastAttemptAt = s.env.NowMs()
		go func() {
			err := s.load(context.WithoutCancel(ctx), isRefresh)
			s.mu.Lock()
			s.loading = nil
			s.mu.Unlock()
			call.err = err
			close(call.done)
		}()
	}
	s.mu.Unlock()

	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// load is the load() of stationService.ts, after its first two statements
// (isRefresh and lastAttemptAt are set by EnsureDataLoaded under the lock).
func (s *Service) load(ctx context.Context, isRefresh bool) error {
	snapshot, err := s.readGTFS(ctx)
	if err != nil {
		s.env.Log.ErrEvent(gtfsLoadFailedEvent{
			Event:        "gtfs_load_failed",
			Timestamp:    jsx.ISOString(s.env.Now()),
			ServingStale: isRefresh,
			Error:        err.Error(),
		})
		if !isRefresh {
			return ErrGTFSLoadFailed
		}
		return nil
	}

	s.mu.Lock()
	s.gtfs.Store(snapshot)
	s.lastLoadedAt = s.env.NowMs()
	s.mu.Unlock()

	if isRefresh {
		s.env.Log.Event(gtfsRefreshedEvent{Event: "gtfs_refreshed", Timestamp: jsx.ISOString(s.env.Now())})
	}
	return nil
}

// readGTFS is the part of load() inside the TypeScript's try block: anything
// that goes wrong in it is a failed load. That includes a panic, which the
// try/catch of the TypeScript would have caught as an exception; the load runs
// on its own goroutine, where a panic would otherwise end the process.
func (s *Service) readGTFS(ctx context.Context) (snapshot *gtfsSnapshot, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	data, err := s.getGTFSData(ctx)
	if err != nil {
		return nil, err
	}
	if len(data.stops) == 0 {
		return nil, errors.New("stops.txt is empty")
	}
	return newGTFSSnapshot(data), nil
}

type gtfsRefreshedEvent struct {
	Event     string `json:"event"`
	Timestamp string `json:"timestamp"`
}

type gtfsLoadFailedEvent struct {
	Event        string `json:"event"`
	Timestamp    string `json:"timestamp"`
	ServingStale bool   `json:"servingStale"`
	Error        string `json:"error"`
}

// SetGTFSData installs stops, transfers and routes as if they had just been
// loaded, so that EnsureDataLoaded has nothing to do until the daily re-check.
// It is for tests: the TypeScript tests replaced getStopsData, getTransfersData
// and getRoutesData with fixed rows and ensureDataLoaded with a no-op. The rows
// are copied.
func (s *Service) SetGTFSData(stops []Stop, transfers []Transfer, routes []Route) {
	snapshot := newGTFSSnapshot(&gtfsData{stops: slices.Clone(stops), transfers: slices.Clone(transfers), routes: slices.Clone(routes)})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gtfs.Store(snapshot)
	s.lastLoadedAt = s.env.NowMs()
	s.lastAttemptAt = s.lastLoadedAt
}

// GetStopsData is getStopsData: the rows of stops.txt, in file order. Empty
// before the first load.
func (s *Service) GetStopsData() []Stop { return s.gtfsData().stops }

// GetTransfersData is getTransfersData: the rows of transfers.txt.
func (s *Service) GetTransfersData() []Transfer { return s.gtfsData().transfers }

// GetRoutesData is getRoutesData: lines from routes.txt (route_id,
// route_short_name, route_long_name, route_color, ...).
func (s *Service) GetRoutesData() []Route { return s.gtfsData().routes }

// GetStopName is getStopName: stop or station name for a GTFS stop ID
// (platform IDs like "635N" included); falls back to the ID.
func (s *Service) GetStopName(stopID string) string {
	data := s.gtfsData()
	if stop, ok := data.stopsByID[stopID]; ok && !data.noStopName {
		return stop.StopName
	}
	return stopID
}

// IsKnownStop is isKnownStop: whether static GTFS has this stop. The real-time
// feeds also use IDs that aren't stations, e.g. the Rockaway Park shuttle ends
// its trips at relay track H19N, past Broad Channel.
func (s *Service) IsKnownStop(stopID string) bool {
	_, ok := s.gtfsData().stopsByID[stopID]
	return ok
}

// FindBestMatches is StationMatcher.findBestMatches(query, getStopsData()):
// the parent stations whose name fits the query, best first. The names were
// normalized when the data was loaded.
func (s *Service) FindBestMatches(query string) []StationMatch {
	return s.gtfsData().index.findBestMatches(query)
}

// ComplexOf is the complexOf helper of toolHandlers.ts,
// getStationInfo(stopId)?.complexId: the station complex of a stop ID, and
// false when the station list does not know the stop.
func (s *Service) ComplexOf(stopID string) (string, bool) {
	return s.stationData().complexOf(stopID)
}

// GroupByComplex is StationMatcher.groupByComplex(matches, complexOf) with the
// station list of this Service.
func (s *Service) GroupByComplex(matches []StationMatch) []StationGroup {
	return GroupByComplex(matches, s.stationData().complexOf)
}
