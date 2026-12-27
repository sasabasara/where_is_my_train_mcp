package difftest

import (
	"testing"

	"whereismytrain/internal/alerts"
	"whereismytrain/internal/env"
	"whereismytrain/internal/feeds"
	"whereismytrain/internal/stations"
	"whereismytrain/internal/tools"
)

// newCaller builds the Go server's tool handlers on top of e: the one place where the code under
// test is wired into the differential tests (TestCorpus).
//
// It is called once per script, inside that script's synctest bubble, after the first corpus is
// active: e.Now() already returns the corpus's capture time and e.HTTP answers from the corpus.
// What the handlers need to respect:
//   - Read the clock only through e.Now (never time.Now directly), make every upstream request
//     through e.HTTP with the exact URLs the TypeScript server uses, keep the disk caches under
//     e.CacheDir and log through e.Log.
//   - Timers (the 5 s feed retry, request timeouts) must be ordinary time.AfterFunc / time.NewTimer /
//     context.WithTimeout created from the calling goroutine or its children, so they live in the
//     bubble and fire when the script advances the clock.
//   - No goroutine may outlive the test: stop background work (polling, pending retries) in
//     t.Cleanup, which runs inside the bubble. synctest.Test waits for every goroutine of the
//     bubble to exit and fails the test with a deadlock if one stays blocked.
//   - A handler must not wait on time during a call (time.Sleep, a timer): the TypeScript handlers
//     never do, and the runner reports it as a "clock" mismatch.
//   - Build the handlers only, without the server's 45 s background poller: the expected answers
//     come from the TypeScript handlers called directly, where data is fetched when a call needs it.
//     Loading static data eagerly here is fine (the clock does not move before the first call),
//     except in the cold-start and fault-startup-* scripts, which are about the first load.
//   - Call returns the handler's JSON text and isError; it returns an error where the TypeScript
//     handler's promise rejected (expected lines with "threw"), whatever the message.
func newCaller(t *testing.T, e *env.Env) tools.Caller {
	t.Helper()
	stationService := stations.New(e)
	feedService := feeds.New(e)
	// Stops the pending feed retries, so that no timer or goroutine outlives the script.
	t.Cleanup(feedService.Close)
	return tools.New(tools.Deps{
		Env:      e,
		Stations: stationService,
		Feeds:    feedService,
		Alerts:   alerts.New(e, feedService, stationService),
	})
}
