package feeds

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The poller: every 25 seconds, forced, so that the cache never lapses.

func TestPollerSettings(t *testing.T) {
	if pollingInterval != 25*time.Second || !pollingForceRefresh {
		t.Errorf("poller: every %v, forced = %v; want every 25s, forced", pollingInterval, pollingForceRefresh)
	}
	// The refresh must come before the cache it replaces runs out, with room
	// for a slow answer from the MTA.
	if room := cacheDurationMs*time.Millisecond - pollingInterval; room < 5*time.Second {
		t.Errorf("only %v between a poll and the cache expiring", room)
	}
	// After a drop the next poll comes early by half of the 5 seconds between
	// the points of the MTA's cycle that a 25-second schedule visits.
	if pollingShiftAfterDrop != 2500*time.Millisecond {
		t.Errorf("a poll after a drop comes %v early, want 2.5s", pollingShiftAfterDrop)
	}
}

func TestStartPolling(t *testing.T) {
	inBubble(t, "keeps the cache warm: no rider waits for the MTA", func(t *testing.T, h *harness) {
		h.mta.delay(250 * time.Millisecond) // a slow day at the MTA
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.svc.StartPolling(ctx)
		time.Sleep(time.Second) // the server has just started

		// A rider asks every 700 ms for five minutes.
		var last *Data
		refreshes := 0
		for asked := time.Duration(0); asked < 5*time.Minute; asked += 700 * time.Millisecond {
			before := time.Now()
			data := h.fetch()
			if waited := time.Since(before); waited != 0 {
				t.Fatalf("%v after start a rider waited %v for the MTA", time.Second+asked, waited)
			}
			if data != last {
				refreshes++
				last = data
			}
			time.Sleep(700 * time.Millisecond)
		}
		// Polls at 0, 25, ..., 300 seconds: thirteen refreshes of eight feeds,
		// and none started by the rider.
		synctest.Wait()
		if got := h.mta.requests(); got != 13*8 {
			t.Errorf("%d requests, want %d", got, 13*8)
		}
		if refreshes != 13 {
			t.Errorf("the rider saw %d different results, want 13", refreshes)
		}
	})

	inBubble(t, "stops when its context is done", func(t *testing.T, h *harness) {
		ctx, cancel := context.WithCancel(context.Background())
		h.svc.StartPolling(ctx)
		advance(60 * time.Second) // polls at 0, 25 and 50 seconds
		cancel()
		advance(10 * time.Minute)
		if got := h.mta.requests(); got != 3*8 {
			t.Errorf("%d requests, want %d: nothing after the stop", got, 3*8)
		}
		// The bubble would not end if the poller's goroutine were still there.
	})

	inBubble(t, "logs a failed poll and carries on", func(t *testing.T, h *harness) {
		h.mta.answer(func(*http.Request) (*http.Response, error) { return respondStatus(503, "down"), nil })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.svc.StartPolling(ctx)
		synctest.Wait()
		if got, want := h.info.String(), "Starting MTA background polling service...\n"; got != want {
			t.Errorf("logged %q, want %q", got, want)
		}
		if got := h.errors.lines(); len(got) != 9 || got[8] != "[Polling] Failed to fetch MTA data: All MTA real-time feeds unavailable" {
			t.Errorf("error lines = %q", got)
		}
		h.mta.answer(h.mta.serveFeeds)
		h.errors.clear()
		advance(25 * time.Second)
		if got := h.errors.String(); got != "" {
			t.Errorf("logged %q after the feeds came back", got)
		}
		if data := h.fetch(); data.FeedStatus.Successful != 8 || h.mta.requests() != 16 {
			t.Errorf("%d feeds after %d requests, want 8 after 16", data.FeedStatus.Successful, h.mta.requests())
		}
	})

	// The poll at 25 seconds finds the drop, the next one (at 47.5 seconds,
	// early because of the drop) looks again while the protection is still in
	// force. Neither that forced refresh nor the retry moves the deadline, and
	// riders never see the gap before it.
	inBubble(t, "its forced refreshes leave a protection's deadline alone", func(t *testing.T, h *harness) {
		h.mta.set(numbered, h.snapshot(lines{"3", 20}))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.svc.StartPolling(ctx) // 0s: 20 trains
		advance(20 * time.Second)
		h.mta.set(numbered, h.snapshot(lines{"3", 5})) // stamped 20s; polled at 25s
		for elapsed := 20; elapsed < 54; elapsed++ {
			if got := count(h.fetch(), "3"); got != 20 {
				t.Fatalf("at %ds riders see %d trains, want the 20 held back", elapsed, got)
			}
			advance(time.Second)
		}
		// 54s. The deadline is 30 seconds after the drop was seen: 55s.
		advance(1500 * time.Millisecond)
		if got := count(h.fetch(), "3"); got != 5 {
			t.Errorf("after the deadline riders see %d trains, want the 5 that are left", got)
		}
		events := h.info.lines()
		var names []string
		for _, e := range events {
			if name, ok := strings.CutPrefix(e, `{"event":"`); ok {
				names = append(names, name[:strings.Index(name, `"`)])
			}
		}
		if want := "feed_drop_detected poll_shifted feed_retry_short feed_protection_expired"; strings.Join(names, " ") != want {
			t.Errorf("events = %v, want %s", names, want)
		}
		if last := events[len(events)-1]; !strings.Contains(last, `"heldForMs":30500,`) {
			t.Errorf("the protection was not ended by the first call after its deadline: %s", last)
		}
		// 8 feeds at 0s, 25s and 47.5s, and the one retry at 30s.
		if got := h.mta.requests(); got != 25 {
			t.Errorf("%d requests, want 25", got)
		}
	})

	inBubble(t, "a forced refresh during a protection can end it early, with a newer snapshot", func(t *testing.T, h *harness) {
		h.mta.set(numbered, h.snapshot(lines{"3", 20}))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.svc.StartPolling(ctx)
		advance(20 * time.Second)
		h.mta.set(numbered, h.snapshot(lines{"3", 5})) // polled at 25s, retried at 30s
		advance(20 * time.Second)
		h.mta.set(numbered, h.snapshot(lines{"3", 21})) // stamped 40s; polled at 47.5s
		advance(11 * time.Second)
		if got := count(h.fetch(), "3"); got != 21 {
			t.Errorf("riders see %d trains, want 21", got)
		}
		if !h.logged(`{"event":"feed_recovered","feed":"1234567s","heldForMs":22500,"sourceAgeMs":7500}`) {
			t.Errorf("no recovery at the 47.5s poll:\n%s", h.info.String())
		}
	})

	// A schedule that lands on the moment the MTA publishes would land on it
	// again every 75 seconds. After a drop the next poll comes 2.5 seconds
	// early, and the 25-second rhythm goes on from there.
	inBubble(t, "a poll that meets a drop moves the schedule", func(t *testing.T, h *harness) {
		h.mta.set(numbered, h.snapshot(lines{"3", 20}))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.svc.StartPolling(ctx) // 0s
		advance(24 * time.Second)
		h.mta.set(numbered, h.snapshot(lines{"3", 5})) // the partial copy, polled at 25s
		advance(2 * time.Second)
		h.mta.set(numbered, h.snapshot(lines{"3", 20})) // complete again at 26s; the retry at 30s finds it

		// Requests for the feed so far: the polls at 0s and 25s.
		at := 26 * time.Second
		for _, step := range []struct {
			until time.Duration
			want  int
			what  string
		}{
			{47 * time.Second, 3, "the retry at 30s"},
			{48 * time.Second, 4, "the poll at 47.5s, not 50s"},
			{72 * time.Second, 4, "nothing until 72.5s"},
			{73 * time.Second, 5, "the poll at 72.5s"},
			{97 * time.Second, 5, "nothing until 97.5s"},
			{98 * time.Second, 6, "the poll at 97.5s"},
		} {
			advance(step.until - at)
			at = step.until
			if got := h.mta.requestsFor(numbered); got != step.want {
				t.Fatalf("at %v: %d requests for the feed, want %d (%s)", at, got, step.want, step.what)
			}
		}
		if !h.logged(`{"event":"poll_shifted","earlierByMs":2500}`) {
			t.Errorf("the shift was not logged:\n%s", h.info.String())
		}
		if !h.logged(`{"event":"feed_recovered","feed":"1234567s","heldForMs":5000,"sourceAgeMs":4000}`) {
			t.Errorf("the retry did not recover the feed:\n%s", h.info.String())
		}
		if got := strings.Count(h.info.String(), "poll_shifted"); got != 1 {
			t.Errorf("%d shifts, want 1: later polls met no drop", got)
		}
		if got := count(h.fetch(), "3"); got != 20 {
			t.Errorf("riders see %d trains, want 20", got)
		}
	})
}

func TestPollingDebugLog(t *testing.T) {
	t.Setenv("DEBUG", "1")
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, testStart)
		h.mta.set(numbered, h.snapshot(lines{"3", 20}))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.svc.StartPolling(ctx)
		synctest.Wait()
		if got, want := h.info.String(), "Starting MTA background polling service...\n[Polling] Fetched 20 entities\n"; got != want {
			t.Errorf("logged %q, want %q", got, want)
		}
	})
}
