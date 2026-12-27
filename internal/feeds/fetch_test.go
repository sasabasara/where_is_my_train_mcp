package feeds

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"whereismytrain/internal/gtfsrt"
)

// Go-only tests of the request layer and of the things that Node's single
// thread gave the TypeScript for free: single-flight, callers that give up,
// and shutting down.

var testStart = time.Date(2026, time.October, 11, 18, 59, 0, 0, time.UTC)

func inBubble(t *testing.T, name string, test func(t *testing.T, h *harness)) {
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { test(t, newHarness(t, testStart)) })
	})
}

// Every branch of fetchSingleFeed, with the TypeScript's error messages.
func TestFetchSingleFeed(t *testing.T) {
	const url = "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct%2Fgtfs-l"
	stamped := func(h *harness, age int64) responder {
		return func(*http.Request) (*http.Response, error) {
			return respondFeed(snapshotAt(h.clock.seconds()-age, lines{"L", 1})), nil
		}
	}
	bytesOf := func(b []byte) responder {
		return func(*http.Request) (*http.Response, error) { return respondBytes(b), nil }
	}
	status := func(code int, text string) responder {
		return func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Status: text, Body: http.NoBody}, nil
		}
	}

	cases := []struct {
		name    string
		respond func(h *harness) responder
		want    string // the error message; "" for a feed that is accepted
	}{
		{"a current feed", func(h *harness) responder { return stamped(h, 0) }, ""},
		{"a feed 4:59 old", func(h *harness) responder { return stamped(h, 299) }, ""},
		{"a feed exactly five minutes old", func(h *harness) responder { return stamped(h, 300) }, "Feed timestamp is more than five minutes old"},
		{"a feed stamped exactly one minute ahead", func(h *harness) responder { return stamped(h, -60) }, ""},
		{"a feed stamped 61 seconds ahead", func(h *harness) responder { return stamped(h, -61) }, "Feed timestamp is more than one minute in the future"},
		{"a feed without a timestamp", func(*harness) responder {
			return bytesOf(encode(&gtfsrt.FeedMessage{Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")}}))
		}, ""},
		{"a feed with timestamp 0", func(*harness) responder { return bytesOf(encode(snapshotAt(0))) }, "Feed timestamp is more than five minutes old"},
		{"an empty body", func(*harness) responder { return bytesOf(nil) }, "Empty response from feed"},
		{"a body that is not a feed", func(*harness) responder { return bytesOf([]byte("<html>oops</html>")) }, "proto:…"},
		{"a feed without its required header", func(*harness) responder {
			return bytesOf(readGzip(t, "rejected", "missing-header.pb.gz"))
		}, "proto:…"},
		{"HTTP 503", func(*harness) responder { return status(503, "503 Service Unavailable") }, "HTTP 503: Service Unavailable"},
		{"HTTP 404 without a reason phrase", func(*harness) responder { return status(404, "") }, "HTTP 404: "},
		{"HTTP 304", func(*harness) responder { return status(304, "304 Not Modified") }, "HTTP 304: Not Modified"},
		{"a request that fails", func(*harness) responder {
			return func(*http.Request) (*http.Response, error) { return nil, errors.New("network down") }
		}, "…network down"},
		{"a server that never answers", func(*harness) responder {
			return func(req *http.Request) (*http.Response, error) {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
		}, "Feed request timed out after 10 seconds"},
		{"a body that stalls", func(*harness) responder {
			return func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: stalledBody{req.Context()}}, nil
			}
		}, "Feed request timed out after 10 seconds"},
	}
	for _, c := range cases {
		inBubble(t, c.name, func(t *testing.T, h *harness) {
			h.mta.answer(c.respond(h))
			decoded, err := h.svc.fetchSingleFeed(url)
			switch {
			case c.want == "":
				if err != nil || decoded == nil || decoded.Entity == nil && decoded.Header == nil {
					t.Errorf("err = %v, want the feed", err)
				}
			case err == nil:
				t.Errorf("accepted, want %q", c.want)
			case strings.HasSuffix(c.want, "…"):
				if !strings.HasPrefix(err.Error(), strings.TrimSuffix(c.want, "…")) {
					t.Errorf("err = %q, want %q", err, c.want)
				}
			case strings.HasPrefix(c.want, "…"):
				if !strings.HasSuffix(err.Error(), strings.TrimPrefix(c.want, "…")) {
					t.Errorf("err = %q, want %q", err, c.want)
				}
			case err.Error() != c.want:
				t.Errorf("err = %q, want %q", err, c.want)
			}
		})
	}

	inBubble(t, "the request is the TypeScript's: GET, the encoded path, one header", func(t *testing.T, h *harness) {
		h.fetch()
		if len(h.mta.seen) != 8 {
			t.Fatalf("%d requests, want 8", len(h.mta.seen))
		}
		var urls []string
		for _, req := range h.mta.seen {
			if req.Method != http.MethodGet || req.Body != nil {
				t.Errorf("%s %s with body %v, want a plain GET", req.Method, req.URL, req.Body)
			}
			if len(req.Header) != 1 || req.Header.Get("User-Agent") != "whereismytrain-mcp/1.0" {
				t.Errorf("headers = %v, want only User-Agent: whereismytrain-mcp/1.0", req.Header)
			}
			// The MTA's path has an encoded slash; it must go out encoded.
			if !strings.HasPrefix(req.URL.EscapedPath(), "/Dataservice/mtagtfsfeeds/nyct%2Fgtfs") {
				t.Errorf("path on the wire is %s", req.URL.EscapedPath())
			}
			urls = append(urls, req.URL.String())
		}
		for _, f := range mtaFeeds {
			found := false
			for _, u := range urls {
				found = found || u == f.url
			}
			if !found {
				t.Errorf("%s (%s) was not requested", f.name, f.url)
			}
		}
	})
}

func TestSingleFlight(t *testing.T) {
	inBubble(t, "every caller waiting on a refresh gets its error", func(t *testing.T, h *harness) {
		h.mta.delay(100 * time.Millisecond)
		h.mta.answer(func(*http.Request) (*http.Response, error) { return respondStatus(503, "down"), nil })
		errs := make([]error, 6)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() { _, errs[i] = h.svc.FetchMTAData(context.Background(), i%2 == 0) })
		}
		wg.Wait()
		for i, err := range errs {
			if err == nil || err.Error() != "All MTA real-time feeds unavailable" {
				t.Errorf("caller %d: err = %v", i, err)
			}
			if err != errs[0] {
				t.Errorf("caller %d got a different error value: not the same refresh", i)
			}
		}
		if got := h.mta.requests(); got != 8 {
			t.Errorf("%d requests, want 8", got)
		}
		// The failure is not cached: the next call tries again.
		h.mta.answer(h.mta.serveFeeds)
		h.fetch()
		if got := h.mta.requests(); got != 16 {
			t.Errorf("%d requests, want 16", got)
		}
	})

	inBubble(t, "a forced call joins the refresh in flight instead of starting another", func(t *testing.T, h *harness) {
		h.mta.delay(100 * time.Millisecond)
		results := make([]*Data, 4)
		var wg sync.WaitGroup
		for i := range results {
			wg.Go(func() {
				time.Sleep(time.Duration(i) * 20 * time.Millisecond) // arrive while it is in flight
				results[i], _ = h.svc.FetchMTAData(context.Background(), true)
			})
		}
		wg.Wait()
		for i, r := range results {
			if r == nil || r != results[0] {
				t.Errorf("caller %d did not get the shared result", i)
			}
		}
		if got := h.mta.requests(); got != 8 {
			t.Errorf("%d requests, want 8", got)
		}
		// Once it is done, a forced call refreshes again even though the cache is fresh.
		h.fetch(true)
		if got := h.mta.requests(); got != 16 {
			t.Errorf("%d requests, want 16", got)
		}
	})

	inBubble(t, "a caller that gives up does not cancel the refresh for the others", func(t *testing.T, h *harness) {
		h.mta.delay(200 * time.Millisecond)
		impatient, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		var gaveUp error
		var gaveUpAfter time.Duration
		var patient *Data
		var patientErr error
		started := time.Now()
		var wg sync.WaitGroup
		wg.Go(func() {
			_, gaveUp = h.svc.FetchMTAData(impatient, false)
			gaveUpAfter = time.Since(started)
		})
		wg.Go(func() {
			time.Sleep(10 * time.Millisecond) // the impatient caller started the refresh
			patient, patientErr = h.svc.FetchMTAData(context.Background(), false)
		})
		wg.Wait()
		if gaveUp != context.DeadlineExceeded || gaveUpAfter != 50*time.Millisecond {
			t.Errorf("impatient caller: err = %v after %v, want its deadline after 50ms", gaveUp, gaveUpAfter)
		}
		if patientErr != nil || patient == nil || patient.FeedStatus.Successful != 8 {
			t.Errorf("patient caller: data = %+v, err = %v, want all 8 feeds", patient, patientErr)
		}
		if got := h.mta.requests(); got != 8 {
			t.Errorf("%d requests, want 8", got)
		}
	})

	inBubble(t, "cached data is returned even to a caller whose context is done", func(t *testing.T, h *harness) {
		want := h.fetch()
		done, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := h.svc.FetchMTAData(done, false)
		if err != nil || got != want {
			t.Errorf("data = %p, err = %v, want the cached %p", got, err, want)
		}
	})
}

func TestClose(t *testing.T) {
	inBubble(t, "stops the pending retry", func(t *testing.T, h *harness) {
		h.seed(numbered, lines{"3", 20})
		h.mta.set(numbered, h.snapshot(lines{"3", 5}))
		if got := count(h.fetch(), "3"); got != 20 {
			t.Fatalf("%d trips, want the 20 held back", got)
		}
		h.svc.Close()
		advance(time.Minute)
		if got := h.mta.requestsFor(numbered); got != 2 {
			t.Errorf("%d requests for the feed, want 2: no retry after Close", got)
		}
	})

	inBubble(t, "aborts the requests in flight", func(t *testing.T, h *harness) {
		h.mta.answer(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		result := make(chan error, 1)
		go func() {
			_, err := h.svc.FetchMTAData(context.Background(), false)
			result <- err
		}()
		synctest.Wait()
		started := time.Now()
		h.svc.Close()
		if err := <-result; err == nil || time.Since(started) != 0 {
			t.Errorf("err = %v after %v, want an error at once", err, time.Since(started))
		}
	})
}
