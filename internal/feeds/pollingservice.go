package feeds

import (
	"context"
	"fmt"
	"os"
	"time"

	"whereismytrain/internal/compat"
)

// The poller keeps the 30-second cache warm so that riders' requests find it
// filled: every 25 seconds, a little before the cache would expire, it forces a
// refresh, so that the cache never lapses between two polls. With a longer
// interval, or without forcing, some requests would find the cache expired and
// wait for the MTA.
//
// A forced refresh is an ordinary refresh that does not look at the cache
// first. It joins a refresh that is already in flight, compares each feed with
// the previous snapshot as usual, and leaves protections alone: their deadline
// is fixed when the drop is seen and is never extended.
//
// Around the moment the MTA publishes a feed it can serve, briefly, a copy
// with whole lines missing. A fixed 25-second schedule that lands on that
// moment lands on it again and again: in production the numbered-lines feed
// came back without the 3 and 4 on every third poll, 75 seconds apart, which
// fits a 15-second publication cycle. The protection held the data each time,
// but it is meant for the occasional drop. So a poll that meets a drop moves
// the schedule: the next poll comes pollingShiftAfterDrop early and the
// 25-second rhythm continues from there. Against a 15- or 30-second cycle the
// polls of a schedule fall 5 seconds apart, and half of that puts all of them
// as far as possible from the moment just hit. The poll comes early rather
// than late so that the cache still never lapses.
const (
	pollingInterval       = 25 * time.Second
	pollingForceRefresh   = true
	pollingShiftAfterDrop = 2500 * time.Millisecond
)

// StartPolling fetches once right away and then every pollingInterval, in the
// background, until ctx is done.
func (s *Service) StartPolling(ctx context.Context) {
	s.env.Log.Line("Starting MTA background polling service...")

	go func() {
		// The schedule starts with the initial fetch, not after it, and does
		// not depend on how long a fetch takes.
		next := time.Now()
		for {
			metDrop := s.fetchData(ctx)
			next = next.Add(pollingInterval)
			if metDrop {
				next = next.Add(-pollingShiftAfterDrop)
				s.env.Log.Event(compat.NewObject().Set("event", "poll_shifted").
					Set("earlierByMs", int(pollingShiftAfterDrop/time.Millisecond)))
			}
			wait := time.Until(next)
			if wait < 0 {
				// The fetch outlasted the interval: poll now and count from here.
				wait, next = 0, time.Now()
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

// fetchData is one poll. It reports whether the poll met a suspicious drop.
func (s *Service) fetchData(ctx context.Context) bool {
	before := s.dropsSeen()
	data, err := s.FetchMTAData(ctx, pollingForceRefresh)
	metDrop := s.dropsSeen() != before
	if err != nil {
		if ctx.Err() != nil {
			return false // stopping
		}
		s.env.Log.ErrLine(fmt.Sprintf("[Polling] Failed to fetch MTA data: %s", err))
		return metDrop
	}
	// Cache is updated internally in FetchMTAData
	if os.Getenv("DEBUG") != "" {
		s.env.Log.Line(fmt.Sprintf("[Polling] Fetched %d entities", len(data.Entity)))
	}
	return metDrop
}
