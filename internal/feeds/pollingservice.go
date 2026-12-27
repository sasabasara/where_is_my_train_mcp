package feeds

import (
	"context"
	"fmt"
	"os"
	"time"
)

// The poller keeps the 30-second cache warm so that riders' requests find it
// filled: it refreshes a little before the cache would expire, and forces the
// refresh so that the cache never lapses between two polls.
//
// This is the one deliberate change from src/services/pollingService.ts, which
// polled every 45 seconds without forcing. There, about a third of the time a
// request found the cache expired and waited for the MTA.
//
// A forced refresh is an ordinary refresh that does not look at the cache
// first. It joins a refresh that is already in flight, compares each feed with
// the previous snapshot as usual, and leaves protections alone: their deadline
// is fixed when the drop is seen and is never extended.
const (
	pollingInterval     = 25 * time.Second
	pollingForceRefresh = true
)

// StartPolling is startPolling: it fetches once right away and then on every
// tick, in the background, until ctx is done.
func (s *Service) StartPolling(ctx context.Context) {
	s.env.Log.Line("Starting MTA background polling service...")

	go func() {
		// The ticker starts with the initial fetch, as setInterval did, not after it.
		ticker := time.NewTicker(pollingInterval)
		defer ticker.Stop()

		// Initial fetch
		s.fetchData(ctx)

		// Schedule periodic fetching
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.fetchData(ctx)
			}
		}
	}()
}

func (s *Service) fetchData(ctx context.Context) {
	data, err := s.FetchMTAData(ctx, pollingForceRefresh)
	if err != nil {
		if ctx.Err() != nil {
			return // stopping
		}
		s.env.Log.ErrLine(fmt.Sprintf("[Polling] Failed to fetch MTA data: %s", err))
		return
	}
	// Cache is updated internally in FetchMTAData
	if os.Getenv("DEBUG") != "" {
		s.env.Log.Line(fmt.Sprintf("[Polling] Fetched %d entities", len(data.Entity)))
	}
}
