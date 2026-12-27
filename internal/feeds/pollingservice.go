package feeds

import (
	"context"
	"fmt"
	"os"
	"time"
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
const (
	pollingInterval     = 25 * time.Second
	pollingForceRefresh = true
)

// StartPolling fetches once right away and then on every tick, in the
// background, until ctx is done.
func (s *Service) StartPolling(ctx context.Context) {
	s.env.Log.Line("Starting MTA background polling service...")

	go func() {
		// The ticker starts with the initial fetch, not after it.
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
