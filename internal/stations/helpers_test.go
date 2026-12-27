package stations

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"whereismytrain/internal/compat"
	"whereismytrain/internal/env"
)

// fakeClock is the clock of a test.
type fakeClock struct {
	mu sync.Mutex
	ms int64
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.UnixMilli(c.ms)
}

func (c *fakeClock) Set(ms int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ms = ms
}

func (c *fakeClock) Add(ms int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ms += ms
}

// fakeTransport answers HTTP requests from a function and counts them.
type fakeTransport struct {
	mu      sync.Mutex
	calls   []string
	respond func(req *http.Request) (*http.Response, error)
}

func (f *fakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req.URL.String())
	respond := f.respond
	f.mu.Unlock()
	if respond == nil {
		return nil, errors.New("network is not allowed in this test")
	}
	return respond(req)
}

func (f *fakeTransport) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeTransport) Respond(respond func(req *http.Request) (*http.Response, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.respond = respond
}

// httpResponse builds a response the way a server would send it.
func httpResponse(status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     http.Header{},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

// syncBuffer collects log output from several goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Lines returns the lines written so far and forgets them.
func (b *syncBuffer) Lines() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	text := strings.TrimSuffix(b.buf.String(), "\n")
	b.buf.Reset()
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// testEnv is an env.Env whose clock, network, cache directory and log belong
// to the test.
type testEnv struct {
	env       *env.Env
	clock     *fakeClock
	transport *fakeTransport
	out, err  *syncBuffer
}

// 2026-09-24T00:00:00Z, the instant the tests start at.
const testNowMs = 1790208000000

func newTestEnv(t testing.TB) *testEnv {
	t.Helper()
	te := &testEnv{
		clock:     &fakeClock{ms: testNowMs},
		transport: &fakeTransport{},
		out:       &syncBuffer{},
		err:       &syncBuffer{},
	}
	te.env = &env.Env{
		Now:      te.clock.Now,
		HTTP:     &http.Client{Transport: te.transport},
		CacheDir: t.TempDir(),
		Log:      env.NewLogger(te.out, te.err),
	}
	return te
}

func mustRead(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func mustWrite(t testing.TB, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o666); err != nil {
		t.Fatal(err)
	}
}

// writeGTFSCache puts the three GTFS files of dir into the cache of te, with a
// .timestamp of the given age.
func writeGTFSCache(t testing.TB, te *testEnv, dir string, ageMs int64) {
	t.Helper()
	for _, file := range requiredFiles {
		mustWrite(t, filepath.Join(te.env.CacheDir, "gtfs_regular", file), mustRead(t, filepath.Join(dir, file)))
	}
	mustWrite(t, filepath.Join(te.env.CacheDir, "gtfs_regular", ".timestamp"), []byte(fmt.Sprint(te.env.NowMs()-ageMs)))
}

// writeStationsCache writes cache/stations/stations.json with the given rows
// (raw JSON) and age.
func writeStationsCache(t testing.TB, te *testEnv, rows []byte, ageMs int64) {
	t.Helper()
	content := fmt.Sprintf(`{"fetchedAt":%d,"rows":%s}`, te.env.NowMs()-ageMs, rows)
	mustWrite(t, filepath.Join(te.env.CacheDir, "stations", "stations.json"), []byte(content))
}

// realStationRows is the "rows" value of testdata/stations/stations.json, the
// copy of the station list that the golden files were generated from.
func realStationRows(t testing.TB) []byte {
	t.Helper()
	var file struct {
		Rows json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(mustRead(t, "testdata/stations/stations.json"), &file); err != nil {
		t.Fatal(err)
	}
	return file.Rows
}

// fixtureStationRows is testdata/fixtures/stations.json as SetStations takes it.
func fixtureStationRows(t testing.TB) []map[string]any {
	t.Helper()
	var rows []map[string]any
	if err := json.Unmarshal(mustRead(t, "testdata/fixtures/stations.json"), &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

var (
	realOnce    sync.Once
	realService *Service
	realErr     error
)

// realData returns a Service loaded from the real MTA files in testdata/gtfs
// and testdata/stations through the disk caches, as the golden files were
// recorded. The network fails if it is touched. The Service is shared by the
// golden tests, which only read it.
func realData(t testing.TB) *Service {
	t.Helper()
	realOnce.Do(func() {
		dir, err := os.MkdirTemp("", "stations-real-")
		if err != nil {
			realErr = err
			return
		}
		te := &testEnv{clock: &fakeClock{ms: testNowMs}, transport: &fakeTransport{}, out: &syncBuffer{}, err: &syncBuffer{}}
		te.env = &env.Env{Now: te.clock.Now, HTTP: &http.Client{Transport: te.transport}, CacheDir: dir, Log: env.NewLogger(te.out, te.err)}
		writeGTFSCache(t, te, "testdata/gtfs", 1000)
		writeStationsCache(t, te, realStationRows(t), 1000)

		s := New(te.env)
		if err := s.EnsureDataLoaded(context.Background()); err != nil {
			realErr = err
			return
		}
		if err := s.EnsureStationInfoLoaded(context.Background()); err != nil {
			realErr = err
			return
		}
		if calls := te.transport.Calls(); len(calls) != 0 {
			realErr = fmt.Errorf("loading from the cache used the network: %v", calls)
			return
		}
		if logged := te.out.String() + te.err.String(); logged != "" {
			realErr = fmt.Errorf("loading from the cache logged: %s", logged)
			return
		}
		realService = s
	})
	if realErr != nil {
		t.Fatal(realErr)
	}
	return realService
}

// goldenFile decodes testdata/golden/<name> into v. The generators gzip the
// golden files (<name>.gz), except the small csv.json.
func goldenFile(t testing.TB, name string, v any) {
	t.Helper()
	if err := json.Unmarshal(goldenBytes(t, name), v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// goldenBytes is the JSON of testdata/golden/<name>.
func goldenBytes(t testing.TB, name string) []byte {
	t.Helper()
	path := filepath.Join("testdata/golden", name)
	var data []byte
	if zipped, err := os.Open(path + ".gz"); err == nil {
		defer zipped.Close()
		unzipped, err := gzip.NewReader(zipped)
		if err != nil {
			t.Fatalf("%s.gz: %v", name, err)
		}
		if data, err = io.ReadAll(unzipped); err != nil {
			t.Fatalf("%s.gz: %v", name, err)
		}
	} else {
		data = mustRead(t, path)
	}
	return data
}

// updateGolden: STATIONS_UPDATE_GOLDEN=1 replaces the entries of matching.json.gz and
// normalize.json.gz that differ from what the package answers now. The inputs stay
// as they are. Review the change as a diff of the unzipped files before committing it.
//
//	STATIONS_UPDATE_GOLDEN=1 go test -count=1 -v -run 'TestGolden(Matching|Normalize)' ./internal/stations
var updateGolden = os.Getenv("STATIONS_UPDATE_GOLDEN") == "1"

// updateGoldenFile decodes testdata/golden/<name>.gz into golden, lets update
// change it and writes it back if update says that entries changed.
func updateGoldenFile(t testing.TB, name string, golden any, update func() (changed int)) {
	t.Helper()
	before := goldenBytes(t, name)
	if err := json.Unmarshal(before, golden); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	// What golden does not hold would be lost
	if same := append(mustMarshal(t, golden), '\n'); !bytes.Equal(same, before) {
		t.Fatalf("%s cannot be rewritten without changing other entries", name)
	}
	changed := update()
	t.Logf("%s: %d entries updated", name, changed)
	if changed == 0 {
		return
	}
	var zipped bytes.Buffer
	zw, err := gzip.NewWriterLevel(&zipped, gzip.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(append(mustMarshal(t, golden), '\n')); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join("testdata/golden", name+".gz"), zipped.Bytes())
}

// decode reads one golden value.
func decode[T any](t testing.TB, raw json.RawMessage) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("golden value %.80s: %v", raw, err)
	}
	return v
}

// failures reports the first mismatches of a golden test and counts the rest.
type failures struct {
	t     testing.TB
	mu    sync.Mutex
	count int
}

func (f *failures) add(format string, args ...any) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count++
	if f.count <= 15 {
		f.t.Errorf(format, args...)
	}
}

// eachParallel calls fn(i) for i in [0, n) on all CPUs. The golden replays are
// independent per case, and the race detector makes them slow in sequence.
func eachParallel(n int, fn func(i int)) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				fn(i)
			}
		})
	}
	wg.Wait()
}

func (f *failures) done() {
	f.t.Helper()
	if f.count > 15 {
		f.t.Errorf("... and %d more mismatches", f.count-15)
	}
}

func mustMarshal(t testing.TB, v any) []byte {
	t.Helper()
	b, err := compat.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestMain removes the cache directory that realData shares between tests.
func TestMain(m *testing.M) {
	code := m.Run()
	if realService != nil {
		os.RemoveAll(realService.env.CacheDir)
	}
	os.Exit(code)
}
