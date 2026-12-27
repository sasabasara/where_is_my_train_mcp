package stations

// Port of src/services/stationData.test.ts (same case names), followed by
// tests of the same behaviour through the real loader: disk cache, download
// of a zip through a fake http.RoundTripper, and concurrent callers.

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

const day = 24 * 60 * 60 * 1000

var unionSqStops = []Stop{{StopID: "635", StopName: "14 St-Union Sq", LocationType: "1"}}

// mockedGTFS is the vi.mock of gtfsManager.js: getGTFSData answers from the
// test and counts its calls.
type mockedGTFS struct {
	calls  atomic.Int32
	mu     sync.Mutex
	result func(ctx context.Context) (*gtfsData, error)
}

func (m *mockedGTFS) resolve(data *gtfsData) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.result = func(context.Context) (*gtfsData, error) { return data, nil }
}

func (m *mockedGTFS) reject(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.result = func(context.Context) (*gtfsData, error) { return nil, err }
}

func (m *mockedGTFS) getGTFSData(ctx context.Context) (*gtfsData, error) {
	m.calls.Add(1)
	m.mu.Lock()
	result := m.result
	m.mu.Unlock()
	return result(ctx)
}

func mockedService(t *testing.T) (*Service, *mockedGTFS, *testEnv) {
	t.Helper()
	te := newTestEnv(t) // the clock stands at Date.UTC(2026, 8, 24)
	s := New(te.env)
	mock := &mockedGTFS{}
	s.getGTFSData = mock.getGTFSData
	return s, mock, te
}

func TestEnsureDataLoaded(t *testing.T) {
	// describe('ensureDataLoaded')
	ctx := context.Background()

	t.Run("shares one load between concurrent callers", func(t *testing.T) {
		s, mock, _ := mockedService(t)
		mock.resolve(&gtfsData{stops: unionSqStops})
		// Promise.all of three calls: all three are waiting before the load finishes
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			load := s.getGTFSData
			s.getGTFSData = func(ctx context.Context) (*gtfsData, error) {
				<-release
				return load(ctx)
			}
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			var wg sync.WaitGroup
			errs := make([]error, 3)
			for i := range errs {
				wg.Go(func() { errs[i] = s.EnsureDataLoaded(ctx) })
			}
			synctest.Wait()
			close(release)
			wg.Wait()
			for _, err := range errs {
				if err != nil {
					t.Errorf("EnsureDataLoaded: %v", err)
				}
			}
		})
		if got := mock.calls.Load(); got != 1 {
			t.Errorf("getGTFSData called %d times", got)
		}
		if got := s.GetStopName("635"); got != "14 St-Union Sq" {
			t.Errorf("GetStopName(635) = %q", got)
		}
	})

	t.Run("throws when the first load fails", func(t *testing.T) {
		s, mock, _ := mockedService(t)
		mock.reject(errors.New("S3 down"))
		err := s.EnsureDataLoaded(ctx)
		if err == nil || err.Error() != "GTFS data loading failed" || !errors.Is(err, ErrGTFSLoadFailed) {
			t.Errorf("EnsureDataLoaded: %v", err)
		}
	})

	t.Run("keeps serving loaded data when a refresh fails, and waits before retrying", func(t *testing.T) {
		s, mock, te := mockedService(t)
		mock.resolve(&gtfsData{stops: unionSqStops})
		if err := s.EnsureDataLoaded(ctx); err != nil {
			t.Fatal(err)
		}

		mock.reject(errors.New("S3 down"))
		te.clock.Add(day + 1)
		if err := s.EnsureDataLoaded(ctx); err != nil {
			t.Errorf("a failed refresh should not be an error: %v", err)
		}
		if !reflect.DeepEqual(s.GetStopsData(), unionSqStops) {
			t.Errorf("stops = %v", s.GetStopsData())
		}

		// No retry storm: calls within 5 minutes don't hit the network again
		if err := s.EnsureDataLoaded(ctx); err != nil {
			t.Error(err)
		}
		if got := mock.calls.Load(); got != 2 {
			t.Errorf("getGTFSData called %d times, want 2", got)
		}

		te.clock.Add(5*60*1000 + 1)
		if err := s.EnsureDataLoaded(ctx); err != nil {
			t.Error(err)
		}
		if got := mock.calls.Load(); got != 3 {
			t.Errorf("getGTFSData called %d times, want 3", got)
		}

		// What the two failed refreshes logged (console.error in the TypeScript)
		want := []string{
			`{"event":"gtfs_load_failed","timestamp":"2026-09-25T00:00:00.001Z","servingStale":true,"error":"S3 down"}`,
			`{"event":"gtfs_load_failed","timestamp":"2026-09-25T00:05:00.002Z","servingStale":true,"error":"S3 down"}`,
		}
		if got := te.err.Lines(); !reflect.DeepEqual(got, want) {
			t.Errorf("logged\n  %q\nwant\n  %q", got, want)
		}
		if got := te.out.Lines(); got != nil {
			t.Errorf("stdout: %q", got)
		}
	})
}

// ---------------------------------------------------------------------------
// The real loader
// ---------------------------------------------------------------------------

// gtfsZip builds the MTA's zip from the three real files, with a file the
// server does not use in front.
func gtfsZip(t *testing.T, replace map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	add := func(name string, content []byte) {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	add("agency.txt", []byte("agency_id,agency_name\nMTA NYCT,MTA New York City Transit\n"))
	for _, name := range requiredFiles {
		content := mustRead(t, filepath.Join("testdata/gtfs", name))
		if text, ok := replace[name]; ok {
			content = []byte(text)
		}
		add(name, content)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func serveZip(te *testEnv, body []byte) {
	te.transport.Respond(func(req *http.Request) (*http.Response, error) {
		return httpResponse(200, body), nil
	})
}

func cachePath(te *testEnv, name string) string {
	return filepath.Join(te.env.CacheDir, "gtfs_regular", name)
}

func TestLoadFromDiskCache(t *testing.T) {
	te := newTestEnv(t)
	writeGTFSCache(t, te, "testdata/gtfs", 6*day)
	s := New(te.env)
	if err := s.EnsureDataLoaded(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(s.GetStopsData()); got != 1488 {
		t.Errorf("%d stops", got)
	}
	if got := len(s.GetTransfersData()); got != 613 {
		t.Errorf("%d transfers", got)
	}
	if got := len(s.GetRoutesData()); got != 29 {
		t.Errorf("%d routes", got)
	}
	if got := s.GetStopName("635N"); got != "14 St-Union Sq" {
		t.Errorf("GetStopName(635N) = %q", got)
	}
	if !s.IsKnownStop("H04N") || s.IsKnownStop("H19N") {
		t.Error("H04N is a station platform, H19N a relay track")
	}
	if calls := te.transport.Calls(); len(calls) != 0 {
		t.Errorf("a fresh cache should not use the network: %v", calls)
	}
	if logged := te.out.String() + te.err.String(); logged != "" {
		t.Errorf("logged %q", logged)
	}
}

func TestExpiredCacheDownloads(t *testing.T) {
	te := newTestEnv(t)
	// A cache that is a week old, with one stop
	writeGTFSCache(t, te, "testdata/gtfs", 7*day)
	mustWrite(t, cachePath(te, "stops.txt"), []byte("stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\nOLD,Old Station,0,0,1,\n"))
	serveZip(te, gtfsZip(t, nil))

	s := New(te.env)
	if err := s.EnsureDataLoaded(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls := te.transport.Calls(); !reflect.DeepEqual(calls, []string{"https://rrgtfsfeeds.s3.amazonaws.com/gtfs_subway.zip"}) {
		t.Errorf("requests: %v", calls)
	}
	if got := len(s.GetStopsData()); got != 1488 || s.IsKnownStop("OLD") {
		t.Errorf("%d stops; the old cache is still in use", got)
	}
	// The cache holds the new files, a new timestamp, and no leftovers
	for _, name := range requiredFiles {
		if got, want := mustRead(t, cachePath(te, name)), mustRead(t, filepath.Join("testdata/gtfs", name)); !bytes.Equal(got, want) {
			t.Errorf("cache %s differs from the downloaded file", name)
		}
	}
	if got := string(mustRead(t, cachePath(te, ".timestamp"))); got != strconv.FormatInt(testNowMs, 10) {
		t.Errorf(".timestamp = %q", got)
	}
	entries, err := os.ReadDir(filepath.Join(te.env.CacheDir, "gtfs_regular"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{".timestamp", "routes.txt", "stops.txt", "transfers.txt"}; !reflect.DeepEqual(names, want) {
		t.Errorf("cache directory: %v, want %v", names, want)
	}
	// A first load is not a refresh: nothing is logged
	if logged := te.out.String() + te.err.String(); logged != "" {
		t.Errorf("logged %q", logged)
	}

	// The next process finds a fresh cache
	again := New(te.env)
	if err := again.EnsureDataLoaded(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(te.transport.Calls()) != 1 || len(again.GetStopsData()) != 1488 {
		t.Errorf("second service: %d requests, %d stops", len(te.transport.Calls()), len(again.GetStopsData()))
	}
}

func TestFailedRefreshKeepsData(t *testing.T) {
	te := newTestEnv(t)
	writeGTFSCache(t, te, "testdata/gtfs", 6*day+23*60*60*1000)
	s := New(te.env)
	ctx := context.Background()
	if err := s.EnsureDataLoaded(ctx); err != nil {
		t.Fatal(err)
	}

	// A day later the cache is more than a week old and the download fails
	te.transport.Respond(func(req *http.Request) (*http.Response, error) {
		return httpResponse(503, []byte("slow down")), nil
	})
	te.clock.Add(day)
	if err := s.EnsureDataLoaded(ctx); err != nil {
		t.Errorf("a failed refresh should not be an error: %v", err)
	}
	if len(s.GetStopsData()) != 1488 || s.GetStopName("R16") != "Times Sq-42 St" {
		t.Error("the loaded data is gone")
	}
	want := []string{`{"event":"gtfs_load_failed","timestamp":"2026-09-25T00:00:00.000Z","servingStale":true,"error":"HTTP 503: Service Unavailable"}`}
	if got := te.err.Lines(); !reflect.DeepEqual(got, want) {
		t.Errorf("logged %q, want %q", got, want)
	}
	if _, err := os.Stat(cachePath(te, "gtfs.zip")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("gtfs.zip should be removed: %v", err)
	}

	// Not again for five minutes
	te.clock.Add(5*60*1000 - 1)
	if err := s.EnsureDataLoaded(ctx); err != nil || len(te.transport.Calls()) != 1 {
		t.Errorf("retry within five minutes: err %v, %d requests", err, len(te.transport.Calls()))
	}
	// Then again, and this time it works
	serveZip(te, gtfsZip(t, map[string]string{"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\nNEW,New Station,0,0,1,\n"}))
	te.clock.Add(1)
	if err := s.EnsureDataLoaded(ctx); err != nil {
		t.Fatal(err)
	}
	if len(te.transport.Calls()) != 2 || len(s.GetStopsData()) != 1 || s.GetStopName("NEW") != "New Station" {
		t.Errorf("after the retry: %d requests, stops %v", len(te.transport.Calls()), s.GetStopsData())
	}
	if got, want := te.out.Lines(), []string{`{"event":"gtfs_refreshed","timestamp":"2026-09-25T00:05:00.000Z"}`}; !reflect.DeepEqual(got, want) {
		t.Errorf("logged %q, want %q", got, want)
	}
	if got := te.err.Lines(); got != nil {
		t.Errorf("stderr: %q", got)
	}
}

func TestFirstLoadFailure(t *testing.T) {
	te := newTestEnv(t)
	te.transport.Respond(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("no route to host")
	})
	s := New(te.env)
	err := s.EnsureDataLoaded(context.Background())
	if !errors.Is(err, ErrGTFSLoadFailed) {
		t.Fatalf("EnsureDataLoaded: %v", err)
	}
	lines := te.err.Lines()
	prefix := `{"event":"gtfs_load_failed","timestamp":"2026-09-24T00:00:00.000Z","servingStale":false,"error":"`
	if len(lines) != 1 || !strings.HasPrefix(lines[0], prefix) || !strings.Contains(lines[0], "no route to host") {
		t.Errorf("logged %q", lines)
	}
	if len(s.GetStopsData()) != 0 || s.GetStopName("R16") != "R16" {
		t.Error("nothing should be loaded")
	}
	// No waiting after a first-load failure: the next call tries again
	if err := s.EnsureDataLoaded(context.Background()); !errors.Is(err, ErrGTFSLoadFailed) || len(te.transport.Calls()) != 2 {
		t.Errorf("second call: %v, %d requests", err, len(te.transport.Calls()))
	}
}

// Many goroutines call both loaders while the clock passes refresh times.
// Run with -race: readers use the data while loads swap it.
func TestConcurrentLoadsAndReaders(t *testing.T) {
	te := newTestEnv(t)
	writeGTFSCache(t, te, "testdata/gtfs", 0)
	writeStationsCache(t, te, realStationRows(t), 0)
	var downloads atomic.Int32
	body, stationRows := gtfsZip(t, nil), realStationRows(t)
	te.transport.Respond(func(req *http.Request) (*http.Response, error) {
		downloads.Add(1)
		if strings.Contains(req.URL.Host, "data.ny.gov") {
			return httpResponse(200, stationRows), nil
		}
		return httpResponse(200, body), nil
	})

	s := New(te.env)
	ctx := context.Background()
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			for i := range 60 {
				if err := s.EnsureDataLoaded(ctx); err != nil {
					t.Errorf("EnsureDataLoaded: %v", err)
					return
				}
				if err := s.EnsureStationInfoLoaded(ctx); err != nil {
					t.Errorf("EnsureStationInfoLoaded: %v", err)
					return
				}
				if got := len(s.GetStopsData()); got != 1488 {
					t.Errorf("%d stops", got)
				}
				if matches := s.FindBestMatches("times sq"); len(matches) == 0 || len(s.GroupByComplex(matches)) == 0 {
					t.Error("no match for times sq")
				}
				if routes := s.GetComplexRoutes("R16"); len(routes) != 12 {
					t.Errorf("complex routes %v", routes)
				}
				if label, _ := s.DirectionLabel("726N"); label != "Queens" {
					t.Errorf("label %q", label)
				}
				if s.GetStopName("635N") != "14 St-Union Sq" || !s.IsKnownStop("R16N") {
					t.Error("stop lookup failed")
				}
				// Workers push the clock over the daily re-check, the weekly download
				// and the 30-day station list now and then
				if worker == 0 && i%10 == 9 {
					te.clock.Add(6 * day)
				}
			}
		})
	}
	wg.Wait()
	if downloads.Load() == 0 {
		t.Error("the clock passed a week and 30 days: expected downloads")
	}
}

// A cancelled caller stops waiting; the load goes on for the others.
func TestCancelledCallerStopsWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		te := newTestEnv(t)
		s := New(te.env)
		release := make(chan struct{})
		s.getGTFSData = func(context.Context) (*gtfsData, error) {
			<-release
			return &gtfsData{stops: unionSqStops}, nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancelled := make(chan error, 1)
		go func() { cancelled <- s.EnsureDataLoaded(ctx) }()
		patientCtx, stop := context.WithCancel(context.Background())
		defer stop()
		patient := make(chan error, 1)
		go func() { patient <- s.EnsureDataLoaded(patientCtx) }()
		synctest.Wait()

		cancel()
		if err := <-cancelled; !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled caller: %v", err)
		}
		close(release)
		if err := <-patient; err != nil {
			t.Errorf("patient caller: %v", err)
		}
		if s.GetStopName("635") != "14 St-Union Sq" {
			t.Error("the load did not finish")
		}
	})
}

// SetGTFSData is the seam other packages use in place of the TypeScript
// tests' vi.mock of getStopsData and ensureDataLoaded.
func TestSetGTFSData(t *testing.T) {
	te := newTestEnv(t)
	s := New(te.env)
	routes := []Route{{RouteID: "L", RouteShortName: "L"}}
	transfers := []Transfer{{FromStopID: "635", ToStopID: "L03"}}
	s.SetGTFSData(mockStops, transfers, routes)

	if err := s.EnsureDataLoaded(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(te.transport.Calls()) != 0 {
		t.Error("EnsureDataLoaded after SetGTFSData used the network")
	}
	if !reflect.DeepEqual(s.GetStopsData(), mockStops) || !reflect.DeepEqual(s.GetRoutesData(), routes) || !reflect.DeepEqual(s.GetTransfersData(), transfers) {
		t.Error("rows differ from what was set")
	}
	if s.GetStopName("101N") != "Times Sq-42 St" || !s.IsKnownStop("101N") || s.IsKnownStop("999") {
		t.Error("stop lookup")
	}
	if got, want := s.FindBestMatches("23 St"), FindBestMatches("23 St", mockStops); !reflect.DeepEqual(got, want) || len(got) != 6 {
		t.Errorf("FindBestMatches = %v", got)
	}

	// MarkStationInfoLoaded does the same for the station list
	if err := s.SetStations(fixtureStationRows(t)); err != nil {
		t.Fatal(err)
	}
	s.MarkStationInfoLoaded()
	if err := s.EnsureStationInfoLoaded(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(te.transport.Calls()) != 0 || s.GetStationInfo("R16") == nil {
		t.Error("EnsureStationInfoLoaded after MarkStationInfoLoaded")
	}
}

// A stops.txt without the columns the TypeScript reads by name.
func TestStopsWithoutColumns(t *testing.T) {
	te := newTestEnv(t)
	writeGTFSCache(t, te, "testdata/gtfs", 0)
	mustWrite(t, cachePath(te, "stops.txt"), []byte("id,location_type\n635,1\n635N,\n"))
	s := New(te.env)
	if err := s.EnsureDataLoaded(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Every row's stop_id is undefined: no ID is known, names fall back to the ID
	if s.IsKnownStop("635") || s.IsKnownStop("") || s.GetStopName("635") != "635" || len(s.GetStopsData()) != 2 {
		t.Errorf("known %v %v, name %q, %d stops", s.IsKnownStop("635"), s.IsKnownStop(""), s.GetStopName("635"), len(s.GetStopsData()))
	}

	// stop_id but no stop_name: the stop is known and its name is the ID
	mustWrite(t, cachePath(te, "stops.txt"), []byte("stop_id,location_type\n635,1\n"))
	te.clock.Add(day)
	if err := s.EnsureDataLoaded(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.IsKnownStop("635") || s.GetStopName("635") != "635" {
		t.Errorf("known %v, name %q", s.IsKnownStop("635"), s.GetStopName("635"))
	}

	// An empty name in a stop_name column is the name
	mustWrite(t, cachePath(te, "stops.txt"), []byte("stop_id,stop_name\n635,\n"))
	te.clock.Add(day)
	if err := s.EnsureDataLoaded(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := s.GetStopName("635"); got != "" {
		t.Errorf("name %q, want empty", got)
	}
}

// A panic inside a load is a failed load, not the end of the process: the load
// runs on its own goroutine. (The TypeScript's try/catch treats any exception so.)
func TestPanicInLoadIsAFailedLoad(t *testing.T) {
	s, mock, te := mockedService(t)
	mock.mu.Lock()
	mock.result = func(context.Context) (*gtfsData, error) { panic("boom") }
	mock.mu.Unlock()
	if err := s.EnsureDataLoaded(context.Background()); !errors.Is(err, ErrGTFSLoadFailed) {
		t.Errorf("EnsureDataLoaded: %v", err)
	}
	want := []string{`{"event":"gtfs_load_failed","timestamp":"2026-09-24T00:00:00.000Z","servingStale":false,"error":"panic: boom"}`}
	if got := te.err.Lines(); !reflect.DeepEqual(got, want) {
		t.Errorf("logged %q, want %q", got, want)
	}
	// and the service still works
	mock.resolve(&gtfsData{stops: unionSqStops})
	if err := s.EnsureDataLoaded(context.Background()); err != nil || s.GetStopName("635") != "14 St-Union Sq" {
		t.Errorf("after the panic: %v", err)
	}
}
