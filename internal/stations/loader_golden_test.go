package stations

// Replays testdata/golden/loader.json.gz: scenarios recorded (see golden_test.go)
// with a fake clock, a fake fetch and a temporary cache directory. After every step the result, the log lines, the URLs fetched,
// the loaded data and the files of the cache must be the same.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"whereismytrain/internal/compat"
	"whereismytrain/internal/env"
)

type loaderStep struct {
	Op       string `json:"op"`
	Path     string `json:"path"`
	Content  string `json:"content"`
	From     string `json:"from"`
	Mode     uint32 `json:"mode"`
	Ms       int64  `json:"ms"`
	GTFS     string `json:"gtfs"`
	Stations string `json:"stations"`
	Parallel int    `json:"parallel"`
	// Runtime: the error texts of this step come from the runtime (file system,
	// zip, JSON, network); only what precedes them is compared.
	Runtime bool `json:"runtime"`

	Result  []string    `json:"result"`
	Logs    [][]string  `json:"logs"`
	Fetches []string    `json:"fetches"`
	State   loaderState `json:"state"`
}

type loaderState struct {
	Stops     int               `json:"stops"`
	Transfers int               `json:"transfers"`
	Routes    string            `json:"routes"`
	Names     []string          `json:"names"`
	Known     []bool            `json:"known"`
	Stations  []json.RawMessage `json:"stations"`
	Complex   []string          `json:"complex"`
	Files     map[string]string `json:"files"`
}

// logRecorder keeps the log lines of both streams in the order they were written.
type logRecorder struct {
	mu    sync.Mutex
	lines [][]string
}

type logStream struct {
	recorder *logRecorder
	name     string
}

func (s logStream) Write(p []byte) (int, error) {
	s.recorder.mu.Lock()
	defer s.recorder.mu.Unlock()
	s.recorder.lines = append(s.recorder.lines, []string{s.name, strings.TrimSuffix(string(p), "\n")})
	return len(p), nil
}

func (r *logRecorder) take() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	lines := r.lines
	r.lines = nil
	return lines
}

// scenarioRun is one scenario being replayed.
type scenarioRun struct {
	t         *testing.T
	clock     *fakeClock
	transport *fakeTransport
	logs      *logRecorder
	env       *env.Env
	service   *Service

	mu       sync.Mutex
	gtfs     string
	stations string
	gate     chan struct{} // when set, HTTP answers wait for it
}

func (r *scenarioRun) respond(req *http.Request) (*http.Response, error) {
	url := req.URL.String()
	r.mu.Lock()
	mode, gate := "unknown", r.gate
	switch {
	case strings.HasPrefix(url, "https://rrgtfsfeeds.s3.amazonaws.com/"):
		mode = r.gtfs
	case strings.HasPrefix(url, "https://data.ny.gov/"):
		mode = r.stations
	}
	r.mu.Unlock()
	if gate != nil {
		<-gate
	}
	switch {
	case strings.HasPrefix(mode, "file:"):
		body, err := os.ReadFile(filepath.Join("testdata/scenario", strings.TrimPrefix(mode, "file:")))
		if err != nil {
			return nil, err
		}
		return httpResponse(200, body), nil
	case strings.HasPrefix(mode, "status:"):
		status, _ := strconv.Atoi(strings.TrimPrefix(mode, "status:"))
		if status == 204 {
			return httpResponse(status, nil), nil
		}
		return httpResponse(status, []byte("error")), nil
	case mode == "down":
		return nil, errors.New("connection refused")
	}
	return nil, fmt.Errorf("unexpected request for %s", url)
}

var nowPlaceholder = regexp.MustCompile(`\{now-(-?\d+)\}`)

// expand replaces "{now-N}" with the clock minus N milliseconds.
func (r *scenarioRun) expand(text string) string {
	return nowPlaceholder.ReplaceAllStringFunc(text, func(m string) string {
		n, _ := strconv.ParseInt(nowPlaceholder.FindStringSubmatch(m)[1], 10, 64)
		return strconv.FormatInt(r.env.NowMs()-n, 10)
	})
}

// ensure calls EnsureDataLoaded or EnsureStationInfoLoaded from `parallel`
// callers at once and returns what each got.
func (r *scenarioRun) ensure(step loaderStep) []string {
	call := r.service.EnsureDataLoaded
	if step.Op == "ensureStations" {
		call = r.service.EnsureStationInfoLoaded
	}
	outcome := func(err error) string {
		switch {
		case err == nil:
			return "ok"
		case step.Runtime && step.Op == "ensureStations":
			return "error"
		}
		return "error: " + err.Error()
	}
	if step.Parallel <= 1 {
		return []string{outcome(call(context.Background()))}
	}

	// The scenario means that all callers are in before the load can finish, so
	// the load is held at a gate until every caller is waiting for it.
	results := make([]string, step.Parallel)
	synctest.Test(r.t, func(t *testing.T) {
		gate := make(chan struct{})
		original := r.service.getGTFSData
		r.service.getGTFSData = func(ctx context.Context) (*gtfsData, error) {
			<-gate
			return original(ctx)
		}
		if step.Op == "ensureStations" {
			r.mu.Lock()
			r.gate = gate
			r.mu.Unlock()
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var wg sync.WaitGroup
		for i := range results {
			wg.Go(func() { results[i] = outcome(call(ctx)) })
		}
		synctest.Wait()
		close(gate)
		wg.Wait()
		synctest.Wait() // the load goroutine has finished too
		r.service.getGTFSData = original
		r.mu.Lock()
		r.gate = nil
		r.mu.Unlock()
	})
	return results
}

// observe reads the state that the scenarios record after every step.
func (r *scenarioRun) observe() loaderState {
	s := r.service
	state := loaderState{
		Stops:     len(s.GetStopsData()),
		Transfers: len(s.GetTransfersData()),
		Names:     []string{},
		Known:     []bool{},
		Complex:   []string{},
		Files:     map[string]string{},
	}
	var routes []string
	for _, route := range s.GetRoutesData() {
		routes = append(routes, route.RouteID)
	}
	state.Routes = strings.Join(routes, " ")
	for _, id := range []string{"R16", "R16N", "635", "Z99", "H19N"} {
		state.Names = append(state.Names, s.GetStopName(id))
	}
	for _, id := range []string{"R16", "Z99", "H19N"} {
		state.Known = append(state.Known, s.IsKnownStop(id))
	}
	for _, id := range []string{"R16", "635N", "D43", "Z99"} {
		raw := json.RawMessage("null")
		if info := s.GetStationInfo(id); info != nil {
			raw = compat.MustMarshal(info)
		}
		state.Stations = append(state.Stations, raw)
	}
	for _, station := range s.GetComplexStations("R16") {
		state.Complex = append(state.Complex, station.StopID)
	}

	root := r.env.CacheDir
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		name := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
		switch {
		case entry.IsDir():
			state.Files[name+"/"] = "dir"
		case strings.HasSuffix(name, ".timestamp"):
			state.Files[name] = string(mustRead(r.t, path))
		default:
			state.Files[name] = "sha256:" + sha256Hex(mustRead(r.t, path))
		}
		return nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return state
}

func sameStations(got, want []json.RawMessage) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if string(got[i]) != string(want[i]) {
			return false
		}
	}
	return true
}

func TestGoldenLoaderScenarios(t *testing.T) {
	var golden struct {
		Scenarios []struct {
			Name    string       `json:"name"`
			NonRoot bool         `json:"nonRoot"`
			Start   int64        `json:"start"`
			Steps   []loaderStep `json:"steps"`
		} `json:"scenarios"`
	}
	goldenFile(t, "loader.json", &golden)
	if len(golden.Scenarios) < 45 {
		t.Fatalf("only %d scenarios in the golden file", len(golden.Scenarios))
	}

	steps, calls := 0, 0
	for _, scenario := range golden.Scenarios {
		steps += len(scenario.Steps)
		t.Run(scenario.Name, func(t *testing.T) {
			if scenario.NonRoot && os.Geteuid() == 0 {
				t.Skip("needs a file system that refuses writes; root is never refused")
			}
			run := &scenarioRun{
				t:         t,
				clock:     &fakeClock{ms: scenario.Start},
				transport: &fakeTransport{},
				logs:      &logRecorder{},
				gtfs:      "down",
				stations:  "down",
			}
			run.transport.Respond(run.respond)
			run.env = &env.Env{
				Now:      run.clock.Now,
				HTTP:     &http.Client{Transport: run.transport},
				CacheDir: t.TempDir(),
				Log:      env.NewLogger(logStream{run.logs, "out"}, logStream{run.logs, "err"}),
			}
			run.service = New(run.env)
			seenFetches := 0

			for i, step := range scenario.Steps {
				label := fmt.Sprintf("step %d (%s)", i+1, step.Op)
				var result []string
				switch step.Op {
				case "file":
					mustWrite(t, filepath.Join(run.env.CacheDir, step.Path), []byte(run.expand(step.Content)))
				case "copy":
					mustWrite(t, filepath.Join(run.env.CacheDir, step.Path), mustRead(t, filepath.Join("testdata/scenario", step.From)))
				case "remove":
					if err := os.RemoveAll(filepath.Join(run.env.CacheDir, step.Path)); err != nil {
						t.Fatal(err)
					}
				case "chmod":
					if err := os.Chmod(filepath.Join(run.env.CacheDir, step.Path), os.FileMode(step.Mode)); err != nil {
						t.Fatal(err)
					}
				case "advance":
					run.clock.Add(step.Ms)
				case "http":
					run.mu.Lock()
					if step.GTFS != "" {
						run.gtfs = step.GTFS
					}
					if step.Stations != "" {
						run.stations = step.Stations
					}
					run.mu.Unlock()
				case "ensureData", "ensureStations":
					result = run.ensure(step)
					calls += len(result)
				default:
					t.Fatalf("%s: unknown op", label)
				}

				if !reflect.DeepEqual(result, step.Result) {
					t.Errorf("%s: result %v, reference server %v", label, result, step.Result)
				}

				logs := run.logs.take()
				if len(logs) != len(step.Logs) {
					t.Errorf("%s: logged %v, reference server %v", label, logs, step.Logs)
				} else {
					for j, want := range step.Logs {
						same := logs[j][0] == want[0] && logs[j][1] == want[1]
						if step.Runtime {
							same = logs[j][0] == want[0] && strings.HasPrefix(logs[j][1], want[1]) && len(logs[j][1]) > len(want[1])
						}
						if !same {
							t.Errorf("%s: logged %q, reference server %q", label, logs[j], want)
						}
					}
				}

				all := run.transport.Calls()
				fetches := all[seenFetches:]
				seenFetches = len(all)
				if len(fetches) != len(step.Fetches) || (len(fetches) > 0 && !reflect.DeepEqual(fetches, step.Fetches)) {
					t.Errorf("%s: fetched %v, reference server %v", label, fetches, step.Fetches)
				}

				state := run.observe()
				want := step.State
				if state.Stops != want.Stops || state.Transfers != want.Transfers || state.Routes != want.Routes {
					t.Errorf("%s: %d stops, %d transfers, routes %q; reference server %d, %d, %q", label,
						state.Stops, state.Transfers, state.Routes, want.Stops, want.Transfers, want.Routes)
				}
				if !reflect.DeepEqual(state.Names, want.Names) || !reflect.DeepEqual(state.Known, want.Known) {
					t.Errorf("%s: names %q known %v; reference server %q %v", label, state.Names, state.Known, want.Names, want.Known)
				}
				if !sameStations(state.Stations, want.Stations) {
					t.Errorf("%s: stations\n  %s\nreference\n  %s", label, state.Stations, want.Stations)
				}
				if !reflect.DeepEqual(state.Complex, want.Complex) {
					t.Errorf("%s: complex %q, reference server %q", label, state.Complex, want.Complex)
				}
				if !reflect.DeepEqual(state.Files, want.Files) {
					t.Errorf("%s: cache files\n  %v\nreference\n  %v", label, state.Files, want.Files)
				}
				if t.Failed() {
					t.FailNow()
				}
			}
		})
	}
	t.Logf("%d scenarios, %d steps, %d ensure...Loaded calls", len(golden.Scenarios), steps, calls)
}

// The log sink of a scenario is the env logger, so the JSON of an event is
// written by env.Logger exactly as the server writes it.
var _ io.Writer = logStream{}
