package feeds

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func respondJSON(body string) responder {
	return func(*http.Request) (*http.Response, error) { return respondBytes([]byte(body)), nil }
}

// Port of src/services/jsonFeeds.test.ts, case for case.
func TestJSONFeeds(t *testing.T) {
	start := time.Date(2026, time.October, 11, 18, 0, 0, 0, time.UTC)

	type loader struct {
		name string
		// data is what the MTA returns: an empty feed.
		data string
		// load calls the fetcher and reports how many rows came back.
		load func(s *Service) (rows int, err error)
	}
	loaders := []loader{
		{"fetchMTAAlerts", `{"entity":[]}`, func(s *Service) (int, error) {
			feed, err := s.FetchMTAAlerts(context.Background())
			if err != nil {
				return 0, err
			}
			if feed.Entity == nil {
				return 0, nil
			}
			return len(feed.Entity), nil
		}},
		{"fetchEquipmentOutages", `[]`, func(s *Service) (int, error) {
			outages, err := s.FetchEquipmentOutages(context.Background())
			if err == nil && outages == nil {
				t.Error("outages is nil, want an empty list")
			}
			return len(outages), err
		}},
	}

	for _, l := range loaders {
		t.Run(l.name+" cache", func(t *testing.T) {
			run := func(name string, test func(t *testing.T, h *harness, load func() error)) {
				t.Run(name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						h := newHarness(t, start)
						h.mta.answer(respondJSON(l.data))
						test(t, h, func() error {
							rows, err := l.load(h.svc)
							if err == nil && rows != 0 {
								t.Errorf("%d rows, want the empty feed", rows)
							}
							return err
						})
					})
				})
			}
			expectRequests := func(t *testing.T, h *harness, want int) {
				t.Helper()
				if got := h.mta.requests(); got != want {
					t.Errorf("%d requests, want %d", got, want)
				}
			}

			run("shares concurrent requests, caches for 30 seconds, and refreshes at expiry", func(t *testing.T, h *harness, load func() error) {
				// The request takes a while, so the three callers share it.
				h.mta.delay(100 * time.Millisecond)
				var wg sync.WaitGroup
				for range 3 {
					wg.Go(func() {
						if err := load(); err != nil {
							t.Error(err)
						}
					})
				}
				wg.Wait()
				h.mta.delay(0)
				expectRequests(t, h, 1)
				// The result was cached when the request finished: 30 seconds from then.
				advance(29_999 * time.Millisecond)
				if err := load(); err != nil {
					t.Fatal(err)
				}
				expectRequests(t, h, 1)
				advance(1 * time.Millisecond)
				if err := load(); err != nil {
					t.Fatal(err)
				}
				expectRequests(t, h, 2)
			})

			run("does not present expired data as current when refresh fails, and recovers next call", func(t *testing.T, h *harness, load func() error) {
				if err := load(); err != nil {
					t.Fatal(err)
				}
				advance(30_000 * time.Millisecond)
				h.mta.next(func(*http.Request) (*http.Response, error) { return respondStatus(503, "unavailable"), nil })
				if err := load(); err == nil || !strings.Contains(err.Error(), "503") {
					t.Errorf("err = %v, want one mentioning 503", err)
				}
				if err := load(); err != nil {
					t.Errorf("err = %v, want the feed again", err)
				}
				expectRequests(t, h, 3)
			})
		})
	}
}

// The rest of this file is not in the TypeScript suite.

func TestJSONFeedErrors(t *testing.T) {
	start := time.Date(2026, time.October, 11, 18, 0, 0, 0, time.UTC)
	alerts := func(s *Service) error { _, err := s.FetchMTAAlerts(context.Background()); return err }
	outages := func(s *Service) error { _, err := s.FetchEquipmentOutages(context.Background()); return err }

	cases := []struct {
		name    string
		load    func(s *Service) error
		respond responder
		want    string // the whole message, or its start when it ends in "…"
	}{
		{"alerts without an entity array", alerts, respondJSON(`{"header":{}}`), "Invalid alerts feed structure"},
		{"alerts with a null entity", alerts, respondJSON(`{"entity":null}`), "Invalid alerts feed structure"},
		{"alerts with an entity object", alerts, respondJSON(`{"entity":{}}`), "Invalid alerts feed structure…"},
		{"alerts that are null", alerts, respondJSON(`null`), "Invalid alerts feed structure"},
		{"alerts that are an array", alerts, respondJSON(`[]`), "Invalid alerts feed structure…"},
		{"alerts that are not JSON", alerts, respondJSON(`<html>`), "invalid character '<' looking for beginning of value"},
		{"alerts with an empty body", alerts, respondJSON(``), "unexpected end of JSON input"},
		{"alerts answered 404", alerts, func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 404, Status: "404 Not Found", Body: http.NoBody}, nil
		}, "HTTP 404: Not Found"},
		{"alerts that stall", alerts, func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: stalledBody{req.Context()}}, nil
		}, "Alerts request timed out after 10 seconds"},
		{"outages that are an object", outages, respondJSON(`{"entity":[]}`), "Invalid equipment outage data structure…"},
		{"outages that are null", outages, respondJSON(`null`), "Invalid equipment outage data structure"},
		{"outages that never answer", outages, func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}, "Equipment outage request timed out after 10 seconds"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, start)
				h.mta.answer(c.respond)
				err := c.load(h.svc)
				if err == nil {
					t.Fatal("no error")
				}
				if prefix, ok := strings.CutSuffix(c.want, "…"); ok {
					if !strings.HasPrefix(err.Error(), prefix) {
						t.Errorf("err = %q, want it to start with %q", err, prefix)
					}
				} else if err.Error() != c.want {
					t.Errorf("err = %q, want %q", err, c.want)
				}
				// A failure is not cached: the next call asks again.
				h.mta.answer(respondJSON(`[]`))
				if c.load(h.svc); h.mta.requests() != 2 {
					t.Errorf("%d requests, want 2", h.mta.requests())
				}
			})
		})
	}

	t.Run("a byte order mark is ignored, as res.json() ignored it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newHarness(t, start)
			h.mta.answer(respondJSON("\ufeff" + `[{"station":"125 St"}]`))
			rows, err := h.svc.FetchEquipmentOutages(context.Background())
			if err != nil || len(rows) != 1 || !rows[0].Station.Is("125 St") {
				t.Errorf("rows = %v, err = %v", rows, err)
			}
		})
	})
}

// A caller that gives up does not take the shared request down with it.
func TestJSONFeedCallerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, time.Date(2026, time.October, 11, 18, 0, 0, 0, time.UTC))
		h.mta.answer(respondJSON(`[{"station":"125 St"}]`))
		h.mta.delay(time.Second)

		impatient, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		type result struct {
			rows []EquipmentOutage
			err  error
		}
		first, second := make(chan result, 1), make(chan result, 1)
		go func() {
			rows, err := h.svc.FetchEquipmentOutages(impatient)
			first <- result{rows, err}
		}()
		go func() {
			rows, err := h.svc.FetchEquipmentOutages(context.Background())
			second <- result{rows, err}
		}()
		if r := <-first; r.err != context.DeadlineExceeded {
			t.Errorf("impatient caller: err = %v, want its own deadline", r.err)
		}
		if r := <-second; r.err != nil || len(r.rows) != 1 {
			t.Errorf("patient caller: rows = %v, err = %v", r.rows, r.err)
		}
		if got := h.mta.requests(); got != 1 {
			t.Errorf("%d requests, want 1", got)
		}
	})
}

func TestFetchEquipmentList(t *testing.T) {
	start := time.Date(2026, time.October, 11, 18, 0, 0, 0, time.UTC)
	const row = `[{"equipmentno":"EL143","station":"125 St"}]`
	list := func(t *testing.T, h *harness) []Equipment {
		t.Helper()
		rows, err := h.svc.FetchEquipmentList(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if rows == nil {
			t.Fatal("list is nil, want a list")
		}
		return rows
	}
	run := func(name string, test func(t *testing.T, h *harness)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, newHarness(t, start)) })
		})
	}

	run("is cached for 24 hours", func(t *testing.T, h *harness) {
		h.mta.answer(respondJSON(row))
		if rows := list(t, h); len(rows) != 1 || !rows[0].EquipmentNo.Is("EL143") {
			t.Fatalf("rows = %v", rows)
		}
		advance(24*time.Hour - time.Millisecond)
		list(t, h)
		if got := h.mta.requests(); got != 1 {
			t.Errorf("%d requests before the day is over, want 1", got)
		}
		advance(time.Millisecond)
		list(t, h)
		if got := h.mta.requests(); got != 2 {
			t.Errorf("%d requests after a day, want 2", got)
		}
	})

	run("an empty list is a result and is cached too", func(t *testing.T, h *harness) {
		h.mta.answer(respondJSON(`[]`))
		list(t, h)
		list(t, h)
		if got := h.mta.requests(); got != 1 {
			t.Errorf("%d requests, want 1", got)
		}
	})

	run("a failure is logged and answered with an empty list, which is not cached", func(t *testing.T, h *harness) {
		h.mta.answer(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 503, Status: "503 Service Unavailable", Body: http.NoBody}, nil
		})
		if rows := list(t, h); len(rows) != 0 {
			t.Errorf("rows = %v, want none", rows)
		}
		if got, want := h.errors.String(), "Failed to fetch equipment list: HTTP 503: Service Unavailable\n"; got != want {
			t.Errorf("logged %q, want %q", got, want)
		}
		h.mta.answer(respondJSON(row))
		if rows := list(t, h); len(rows) != 1 {
			t.Errorf("rows = %v, want the list on the next call", rows)
		}
	})

	run("a failure after a day is answered with the old list", func(t *testing.T, h *harness) {
		h.mta.answer(respondJSON(row))
		list(t, h)
		advance(24 * time.Hour)
		for _, bad := range []string{`{"not":"a list"}`, `null`, `oops`} {
			h.errors.clear()
			h.mta.answer(respondJSON(bad))
			if rows := list(t, h); len(rows) != 1 || !rows[0].EquipmentNo.Is("EL143") {
				t.Errorf("after %s: rows = %v, want the old list", bad, rows)
			}
			if !strings.HasPrefix(h.errors.String(), "Failed to fetch equipment list: ") {
				t.Errorf("after %s: logged %q", bad, h.errors.String())
			}
		}
		if got := h.mta.requests(); got != 4 {
			t.Errorf("%d requests, want 4: the old list is served but not re-cached", got)
		}
	})

	run("a stalled request is given up after 10 seconds", func(t *testing.T, h *harness) {
		h.mta.answer(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: stalledBody{req.Context()}}, nil
		})
		started := time.Now()
		list(t, h)
		if waited := time.Since(started); waited != 10*time.Second {
			t.Errorf("gave up after %v, want 10s", waited)
		}
		if got, want := h.errors.String(), "Failed to fetch equipment list: Equipment list request timed out after 10 seconds\n"; got != want {
			t.Errorf("logged %q, want %q", got, want)
		}
	})

	run("concurrent callers each make their own request, as in the TypeScript", func(t *testing.T, h *harness) {
		h.mta.answer(respondJSON(row))
		h.mta.delay(100 * time.Millisecond)
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() { list(t, h) })
		}
		wg.Wait()
		if got := h.mta.requests(); got != 3 {
			t.Errorf("%d requests, want 3", got)
		}
	})

	run("a caller that gives up still lets the download fill the cache", func(t *testing.T, h *harness) {
		h.mta.answer(respondJSON(row))
		h.mta.delay(time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if _, err := h.svc.FetchEquipmentList(ctx); err != context.DeadlineExceeded {
			t.Errorf("err = %v, want the caller's deadline", err)
		}
		advance(time.Second)
		h.mta.delay(0)
		list(t, h)
		if got := h.mta.requests(); got != 1 {
			t.Errorf("%d requests, want 1", got)
		}
	})
}
