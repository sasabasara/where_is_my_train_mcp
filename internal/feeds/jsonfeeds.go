package feeds

import (
	"bytes"
	"context"
	"fmt"
	"sync"
)

// The JSON feeds of mtaService.ts: fetchJSON, cachedJSON, fetchMTAAlerts,
// fetchEquipmentOutages and fetchEquipmentList.

const (
	alertsURL           = "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/camsys%2Fsubway-alerts.json"
	equipmentOutagesURL = "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct%2Fnyct_ene.json"
	equipmentListURL    = "https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/nyct%2Fnyct_ene_equipments.json"
)

const equipmentListTTLMs = 24 * 60 * 60 * 1000

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// fetchJSON downloads one JSON resource and returns its text for the caller to
// parse. label names the feed in the timeout error. Like the feed requests it
// runs on the service's own context, with the 10-second deadline covering the
// body.
func (s *Service) fetchJSON(url, label string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(s.ctx, requestTimeout)
	defer cancel()

	body, err := s.get(ctx, url)
	if err != nil {
		if isAbortError(err) {
			return nil, fmt.Errorf("%s request timed out after 10 seconds", label)
		}
		return nil, err
	}
	// res.json() decoded the body as UTF-8, which drops a leading byte order
	// mark; encoding/json would reject it.
	return bytes.TrimPrefix(body, utf8BOM), nil
}

// cachedJSON is the TypeScript helper of the same name:
// share concurrent calls and cache successful results for 30 seconds. Expired outage/alert
// data is never silently served as current when a refresh fails.
//
// There is no background refresh: the first call after expiry fetches, and
// callers that arrive meanwhile wait for that request and get its result or
// its error. A failed request is not cached; the next call tries again.
type cachedJSON[T any] struct {
	s    *Service
	load func() (T, error)

	mu        sync.Mutex
	value     T
	fetchedAt float64
	pending   *jsonCall[T]
}

// jsonCall is the pending promise: one request that waiting callers share.
type jsonCall[T any] struct {
	done  chan struct{} // closed when value and err are set
	value T
	err   error
}

func newCachedJSON[T any](s *Service, load func() (T, error)) *cachedJSON[T] {
	return &cachedJSON[T]{s: s, load: load}
}

// get returns the cached value or waits for the shared request. ctx only
// bounds this caller's wait; the request itself always runs to its end so
// that the other callers, and the cache, get its result.
func (c *cachedJSON[T]) get(ctx context.Context) (T, error) {
	c.mu.Lock()
	if c.fetchedAt > 0 && c.s.now()-c.fetchedAt < cacheDurationMs {
		value := c.value
		c.mu.Unlock()
		return value, nil
	}
	call := c.pending
	if call == nil {
		call = &jsonCall[T]{done: make(chan struct{})}
		c.pending = call
		go func() {
			value, err := c.load()

			c.mu.Lock()
			if err == nil {
				c.value = value
				c.fetchedAt = c.s.now()
			}
			c.pending = nil
			c.mu.Unlock()
			call.value, call.err = value, err
			close(call.done)
		}()
	}
	c.mu.Unlock()

	select {
	case <-call.done:
		return call.value, call.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// FetchMTAAlerts is fetchMTAAlerts: the subway alerts, cached for 30 seconds.
//
// JSON flavour of the alerts feed: same GTFS-RT shape, but with the MTA "Mercury"
// extension (alert_type, priority, created/updated) already decoded.
//
// The result is shared between callers and must not be modified.
func (s *Service) FetchMTAAlerts(ctx context.Context) (*AlertFeed, error) {
	return s.alerts.get(ctx)
}

func (s *Service) loadMTAAlerts() (*AlertFeed, error) {
	body, err := s.fetchJSON(alertsURL, "Alerts")
	if err != nil {
		return nil, err
	}
	return decodeAlerts(body)
}

// FetchEquipmentOutages is fetchEquipmentOutages: current and upcoming
// elevator/escalator outages, cached for 30 seconds. The result is never nil,
// is shared between callers and must not be modified.
func (s *Service) FetchEquipmentOutages(ctx context.Context) ([]EquipmentOutage, error) {
	return s.outages.get(ctx)
}

func (s *Service) loadEquipmentOutages() ([]EquipmentOutage, error) {
	body, err := s.fetchJSON(equipmentOutagesURL, "Equipment outage")
	if err != nil {
		return nil, err
	}
	return decodeRows[EquipmentOutage](body, "Invalid equipment outage data structure")
}

// FetchEquipmentList is fetchEquipmentList: the full elevator/escalator
// inventory, cached for a day. It is enrichment only, so a failed download is
// logged and answered with the previous list, or an empty one when there is
// none; the only error it returns is ctx's. The result is never nil, is shared
// between callers and must not be modified.
//
// As in the TypeScript, callers that find the cache empty or expired at the
// same time each make their own request.
func (s *Service) FetchEquipmentList(ctx context.Context) ([]Equipment, error) {
	s.equipmentMu.Lock()
	if s.equipmentListCached && s.now()-s.equipmentListFetchedAt < equipmentListTTLMs {
		list := s.equipmentListCache
		s.equipmentMu.Unlock()
		return list, nil
	}
	s.equipmentMu.Unlock()

	// The download finishes and fills the cache even if this caller stops waiting.
	done := make(chan []Equipment, 1)
	go func() { done <- s.loadEquipmentList() }()
	select {
	case list := <-done:
		return list, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) loadEquipmentList() []Equipment {
	data, err := func() ([]Equipment, error) {
		body, err := s.fetchJSON(equipmentListURL, "Equipment list")
		if err != nil {
			return nil, err
		}
		return decodeRows[Equipment](body, "Invalid equipment list structure")
	}()

	s.equipmentMu.Lock()
	defer s.equipmentMu.Unlock()
	if err != nil {
		// Enrichment only — serve stale data (or nothing) rather than fail the outage lookup
		s.env.Log.ErrLine("Failed to fetch equipment list: " + err.Error())
		if s.equipmentListCached {
			return s.equipmentListCache
		}
		return []Equipment{}
	}
	s.equipmentListCache = data
	s.equipmentListCached = true
	s.equipmentListFetchedAt = s.now()
	return data
}
