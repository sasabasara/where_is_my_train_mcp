#!/usr/bin/env node
// Write the hand-made scenario scripts (cache expiry, drop protection, upstream faults, long idle
// periods) to testdata/scripts/. Unlike gencalls.mjs nothing here is random: each scenario is a
// fixed sequence of corpus switches, clock advances and calls.
//
//   node internal/difftest/oracle/scenarios.mjs [outDir]
//
// The stop IDs are stable GTFS IDs; the comments give the station and its daytime lines.
import path from 'node:path';
import { SCRIPTS_DIR, REPO, writeJsonl } from './lib.mjs';

const outDir = path.resolve(process.argv[2] ?? SCRIPTS_DIR);

const note = text => ({ op: 'note', text });
const corpus = name => ({ op: 'corpus', name });
const advance = ms => ({ op: 'advance', ms });
const logs = () => ({ op: 'logs' });
const call = (tool, args = {}) => ({ op: 'call', tool, args });
const nt = args => call('next_trains', args);
const ss = args => call('service_status', args);
const sd = args => call('service_disruptions', args);
const sa = args => call('subway_alerts', args);
const ee = args => call('elevator_and_escalator_status', args);
const SECOND = 1000, MINUTE = 60 * SECOND, HOUR = 60 * MINUTE, DAY = 24 * HOUR;

// A little of every tool: arrivals from four feeds, alerts, outages, static data
const EVERYTHING = [
  nt({ stop_id: '127' }),                              // Times Sq-42 St complex: 1 2 3 7 A C E N Q R W S
  nt({ stop_id: '635', limit: 3 }),                    // 14 St-Union Sq: 4 5 6 L N Q R W
  nt({ stop_id: 'L08' }),                              // Bedford Av: L
  nt({ stop_id: 'S31' }),                              // St George: SIR
  nt({ stop_id: 'H04', direction: 'rockaways' }),      // Broad Channel: A S
  nt({ stop_id: '120', to_stop_id: '127', limit: 10 }),// 96 St to Times Sq: 1 local, 2/3 express
  nt({ station: 'court sq', to: '23 st' }),            // destination name that fits several stations
  ss({}), ss({ line: 'L' }), ss({ line: 'B' }),
  sa({}), sa({ line: 'A', active_only: false }),
  sd({}), sd({ line: 'A' }),
  ee({}), ee({ station: '125 St' }),
  call('find_station', { query: 'union sq' }),
  call('station_transfers', { stop_id: '635' }),
  call('nearest_station', { lat: 40.7359, lon: -73.9911, limit: 2 })
];

// Stations where the 3 and 4 stop, plus controls: the 1 (same feed), the L and G (other feeds)
const NUMBERED = [
  nt({ stop_id: '234' }),                                   // Nevins St: 2 3 4 5
  nt({ stop_id: '234', line: '3' }),
  nt({ stop_id: '234', line: '4', limit: 10 }),
  nt({ stop_id: '250', limit: 10 }),                        // Crown Hts-Utica Av: 3 4
  nt({ stop_id: '301' }),                                   // Harlem-148 St: 3 (terminal)
  nt({ stop_id: '401' }),                                   // Woodlawn: 4 (terminal)
  nt({ stop_id: '635', line: '4', direction: 'uptown' }),   // 14 St-Union Sq
  nt({ stop_id: '120', line: '3', to_stop_id: '127' }),     // 96 St to Times Sq on the 3
  nt({ station: 'borough hall', line: '4', to: 'union sq' }),
  nt({ stop_id: '127', line: '1' }),                        // control: the 1, in the same feed
  nt({ stop_id: '119' }),                                   // control: 103 St, only the 1
  nt({ stop_id: 'L08' }),                                   // control: Bedford Av, the L feed
  nt({ stop_id: 'G22' }),                                   // control: Court Sq, the G feed
  ss({ line: '3' }), ss({ line: '4' }), ss({ line: '1' }), ss({ line: 'L' }), ss({}),
  sd({ line: '3' }), sd({ line: '4' })
];

// A running server has its static data loaded before the first request (server.ts preloads it).
// Scenarios that are not about start-up begin with a call that does the same.
const WARMUP = [call('find_station', { query: 'times sq' })];

const scenarios = {};

scenarios.cache = [
  note('Cache behaviour. The eight feeds share a 30 s cache; alerts and outages each have their own 30 s cache; ' +
    'the equipment list is kept for 24 h. Corpus B was recorded 62 s after A, C 70 s after A.'),
  corpus('A'), ...EVERYTHING, logs(),
  note('20 s later, upstream already has B: everything is still answered from A (only the minutes change).'),
  corpus('B'), advance(20 * SECOND), ...EVERYTHING,
  note('31 s after the first fetch: feeds, alerts and outages are fetched again, now B.'),
  advance(11 * SECOND), ...EVERYTHING, logs(),
  note('The boundary: 29.999 s after that fetch nothing is refetched, 1 ms later it is (now C).'),
  corpus('C'), advance(29999), ...EVERYTHING,
  advance(1), ...EVERYTHING, logs()
];

scenarios['drop-recover'] = [
  note('Drop protection as seen in production: the numbered-lines feed arrives without the 3 and 4, and is whole again ' +
    'on the retry 5 s later. Expect feed_drop_detected (protected), 3/4 trains still listed, then feed_recovered.'),
  corpus('A'), ...NUMBERED, logs(),
  note('31 s later the feed comes back without routes 3 and 4 (corpus B-partial).'),
  corpus('B-partial'), advance(31 * SECOND), ...NUMBERED, logs(),
  note('The background retry fires 5 s after detection and gets a newer, complete feed (corpus C).'),
  corpus('C'), advance(5100), ...NUMBERED, logs(),
  note('The next ordinary refresh, 31 s later.'),
  advance(31 * SECOND), ...NUMBERED, logs()
];

scenarios['drop-retry-same-version'] = [
  note('The same fault, but the retry gets corpus B itself: complete, yet with the same header timestamp as the partial ' +
    'feed it was cut from. The server only counts a newer feed version as a recovery, so it logs feed_retry_short, keeps ' +
    'holding, and the protection runs out at its deadline (feed_protection_expired) with the complete feed as the result. ' +
    'The 3 and 4 are listed throughout.'),
  corpus('A'), ...NUMBERED, logs(),
  corpus('B-partial'), advance(31 * SECOND), ...NUMBERED, logs(),
  corpus('B'), advance(5100), ...NUMBERED, logs(),
  note('The next ordinary refresh, 31 s later, past the protection deadline.'),
  advance(31 * SECOND), ...NUMBERED, logs()
];

scenarios['drop-norecover'] = [
  note('Drop protection when the feed never recovers: upstream stays on B-partial. The retry is short too ' +
    '(feed_retry_short), the held trains stay until the protection deadline, then feed_protection_expired and the 3/4 are gone.'),
  corpus('A'), ...NUMBERED, logs(),
  corpus('B-partial'), advance(31 * SECOND), ...NUMBERED, logs(),
  note('Retry after 5 s: the same partial feed again.'),
  advance(5100), ...NUMBERED, logs(),
  note('10 s later: still inside the protection window.'),
  advance(10 * SECOND), ...NUMBERED, logs(),
  note('10 s later: past the deadline (60 s after the last good feed was produced), cache not yet expired.'),
  advance(10 * SECOND), ...NUMBERED, logs(),
  note('The next ordinary refresh, still partial: accepted as it is.'),
  advance(31 * SECOND), ...NUMBERED, logs()
];

scenarios['drop-retry-fails'] = [
  note('Drop protection when the retry itself fails (HTTP 503): feed_retry_failed, the protection is not extended, ' +
    'and it expires at its deadline.'),
  corpus('A'), ...NUMBERED, logs(),
  corpus('B-partial'), advance(31 * SECOND), ...NUMBERED, logs(),
  corpus('B-numbered503'), advance(5100), ...NUMBERED, logs(),
  note('20 s later: past the deadline.'),
  advance(20 * SECOND), ...NUMBERED, logs(),
  note('The next ordinary refresh finds a complete feed (corpus C).'),
  corpus('C'), advance(31 * SECOND), ...NUMBERED, logs()
];

scenarios['drop-unprotected'] = [
  note('A drop that cannot be protected: the partial feed arrives 62 s after the last good one, whose data is by then ' +
    'more than 60 s old. Expect feed_drop_detected with protected=false and the 3/4 gone at once.'),
  corpus('A'), ...NUMBERED, logs(),
  corpus('B-partial'), advance(62 * SECOND), ...NUMBERED, logs(),
  note('5 s later: no retry was scheduled.'),
  advance(5100), ...NUMBERED, logs(),
  corpus('C'), advance(31 * SECOND), ...NUMBERED, logs()
];

scenarios['drop-too-old'] = [
  note('A drop after a long gap: the last good feed is more than 120 s old, so the two are not compared at all. ' +
    'No feed_ event, the partial feed is simply the new state.'),
  corpus('A'), ...NUMBERED, logs(),
  corpus('B-partial'), advance(125 * SECOND), ...NUMBERED, logs()
];

scenarios.aging = [
  note('No new data from upstream: corpus A is served again and again while the clock runs. A feed whose header ' +
    'timestamp is 5 minutes old is rejected, so the feeds drop out one after another (unavailableFeeds), then all are gone.'),
  corpus('A'), ...EVERYTHING, logs(),
  note('4 min 40 s later: every feed is still younger than 5 minutes.'),
  advance(280 * SECOND), ...EVERYTHING, logs(),
  note('+290 s: the G feed (header 10.9 s before capture) is too old.'),
  advance(10 * SECOND), ...EVERYTHING, nt({ stop_id: 'G22' }), ss({ line: 'G' }), sd({ line: 'G' }), logs(),
  note('+292.5 s: g, si and bdfm are out.'),
  advance(2500), ...EVERYTHING, ss({ line: 'G' }), sd({ line: 'SIR' }), logs(),
  note('+294.5 s: only the J/Z feed is left.'),
  advance(2000), ...EVERYTHING, nt({ stop_id: 'M11' }), ss({ line: 'J' }), ss({ line: '1' }), sd({ line: '1' }), logs(),
  note('+299.5 s: all eight feeds are out; arrivals and service_status fail, alerts still answer.'),
  advance(5000), ...EVERYTHING, sd({ line: '1' }), logs(),
  note('Fresh data again (corpus C, about 4.5 minutes old on this clock but valid).'),
  corpus('C'), advance(31 * SECOND), ...EVERYTHING, logs()
];

scenarios['fault-feeds'] = [
  note('Feeds failing at the HTTP level while older data is still usable: staleFeeds, then unavailableFeeds, then nothing.'),
  corpus('A'), ...EVERYTHING, nt({ stop_id: 'A27' }), nt({ stop_id: 'G22' }), logs(),
  note('31 s later: ace answers 503, l an empty body, g an HTML page. Their last good data (A) is included as stale.'),
  corpus('C-feedfaults'), advance(31 * SECOND), ...EVERYTHING, nt({ stop_id: 'A27' }), nt({ stop_id: 'G22' }), ss({ line: 'G' }), logs(),
  note('40 s later (+71 s, when every header of corpus C is in the past) upstream is healthy: nothing stale any more.'),
  corpus('C'), advance(40 * SECOND), ...EVERYTHING, nt({ stop_id: 'A27' }), logs(),
  note('31 s later every feed answers 503: all eight are stale but served.'),
  corpus('C-feeds503'), advance(31 * SECOND), ...EVERYTHING, logs(),
  note('+366.5 s: the last good g, jz, 1234567s and si data is over 5 minutes old (unavailable), the rest still stale.'),
  advance(264500), ...EVERYTHING, ss({ line: 'G' }), sd({ line: 'G' }), ss({ line: 'N' }), logs(),
  note('+371.5 s: nothing usable is left.'),
  advance(5000), ...EVERYTHING, logs()
];

const JSON_FEEDS = [
  sa({}), sa({ line: 'A' }), sa({ active_only: false, severity: 'PLANNED' }),
  sd({}), sd({ line: '4' }), sd({ location: 'times sq' }),
  ss({}), ss({ line: '4' }),
  ee({}), ee({ station: '125 St' }), ee({ station: 'times sq', outage_type: 'all' }), ee({ station: 'no such place' }),
  ee({ outage_type: 'upcoming', equipment_type: 'elevator', ada_only: true }),
  nt({ stop_id: '127', limit: 2 })
];
scenarios['fault-json'] = [
  note('The JSON feeds failing. First the equipment list is down from the start: outages are listed without ' +
    'alternativeRoute and without equipmentListed.'),
  corpus('A-equipment503'), ...WARMUP, ...JSON_FEEDS, logs(),
  note('31 s later everything is up (the equipment list is asked for on every call until it loads).'),
  corpus('A'), advance(31 * SECOND), ...JSON_FEEDS, logs(),
  note('31 s later alerts, outages and equipment all answer 503. Expired alerts/outages are never served as current; ' +
    'the equipment list is kept for 24 h.'),
  corpus('A-json503'), advance(31 * SECOND), ...JSON_FEEDS, logs(),
  note('31 s later they answer 200 with "{}" (wrong shape).'),
  corpus('A-jsonshape'), advance(31 * SECOND), ...JSON_FEEDS, logs(),
  note('31 s later they answer 200 with an HTML page.'),
  corpus('A-jsongarbage'), advance(31 * SECOND), ...JSON_FEEDS, logs(),
  note('31 s later everything is up again.'),
  corpus('A'), advance(31 * SECOND), ...JSON_FEEDS, logs(),
  note('A day later the equipment list is due again and is down: the old list keeps being used.'),
  corpus('A-equipment503'), advance(DAY), ee({}), ee({ station: '125 St' }), ee({ station: 'times sq', outage_type: 'all' }), logs()
];

const STATIC = [
  call('find_station', { query: 'times sq' }),
  call('find_station', { query: '23 st' }),
  call('find_station', { query: 'union sq' }),
  call('station_transfers', { stop_id: '635' }),
  call('station_transfers', { station: 'times sq' }),
  call('station_transfers', { station: '57 st', line: 'N' }),
  call('nearest_station', { lat: 40.7359, lon: -73.9911, limit: 3 }),
  call('nearest_station', { lat: 40.7359, lon: -73.9911, accessible_only: true }),
  call('nearest_station', { lat: 40.7359, lon: -73.9911, service_filter: ['L'] }),
  nt({ stop_id: '127', limit: 3 }),
  nt({ stop_id: '635N', limit: 3 }),
  nt({ station: 'union sq', direction: 'uptown', limit: 3 }),
  nt({ station: '57 st', line: 'N', limit: 3 }),
  nt({ stop_id: '726', limit: 3 }),                    // 34 St-Hudson Yards: a terminal
  nt({ stop_id: '120', to: 'times sq', limit: 3 }),
  nt({ stop_id: '127', line: 'B' }),
  sd({}), sd({ line: 'B' }), ss({ line: 'B' }),
  ee({ station: 'times sq' })
];
for (const [name, faulty, what] of [
  ['fault-startup-stations', 'A-stations503', 'answers 503'],
  ['fault-startup-stations-empty', 'A-stationsempty', 'answers 200 with "[]"']
]) {
  scenarios[name] = [
    note(`The MTA station list ${what} when the server first needs it: tools fall back to plain GTFS ` +
      '(no complexes, direction labels, lines or accessibility). It is tried again an hour later.'),
    corpus(faulty), ...STATIC, logs(),
    note('31 s later the list would load, but the next attempt is only due after an hour.'),
    corpus('A'), advance(31 * SECOND), ...STATIC, logs(),
    note('59 min 59 s after the failure: still the fallback.'),
    advance(HOUR - 32 * SECOND), ...STATIC, logs(),
    note('One hour after the failure: the list loads.'),
    advance(SECOND), ...STATIC, logs()
  ];
}
for (const [name, faulty, what] of [
  ['fault-startup-gtfs', 'A-gtfs404', 'answers 404'],
  ['fault-startup-gtfs-garbage', 'A-gtfsgarbage', 'is not a zip file']
]) {
  scenarios[name] = [
    note(`The static GTFS download ${what} when the server first needs it: the handlers that need stops fail ` +
      '(their promise rejects; the MCP layer answers "temporarily unavailable"), the others answer without station names. ' +
      'Every call tries the download again.'),
    corpus(faulty), ...STATIC, sa({}), ss({}), logs(),
    note('The download works again (no clock change needed).'),
    corpus('A'), ...STATIC, sa({}), ss({}), logs()
  ];
}

scenarios['cold-start'] = [
  note('Order matters before static GTFS is loaded: service_disruptions does not load it, so the very first answer ' +
    'names affected stations by stop ID. (The real server preloads at startup; this is the handler on its own.)'),
  corpus('A'),
  sd({}), sd({ location: 'times sq' }), sd({ line: 'A' }), sa({}), ss({}), ee({ station: '125 St' }),
  note('service_status for a line without trains loads GTFS (for servicePattern); from here on names are used.'),
  ss({ line: 'B' }),
  sd({}), sd({ location: 'times sq' }), sd({ line: 'A' }),
  note('The first tool that needs the station list loads it.'),
  nt({ stop_id: '127', limit: 2 }), sd({}), logs()
];

const TIME = [
  sa({}), sa({ active_only: false }), sa({ line: 'A', active_only: false }), sa({ category: 'PLANNED_WORK', active_only: false }),
  sd({}), sd({ line: 'A' }), sd({ location: 'times sq' }), sd({ severity: 'PLANNED' }),
  ss({}), ss({ line: 'A' }),
  ee({}), ee({ station: '125 St' }), ee({ outage_type: 'upcoming' }),
  call('find_station', { query: 'times sq' }),
  call('station_transfers', { stop_id: '635' }),
  call('nearest_station', { lat: 40.7359, lon: -73.9911, limit: 2 }),
  nt({ stop_id: '127', limit: 2 })
];
scenarios['time-travel'] = [
  note('Long idle periods with unchanged upstream data (corpus A, Saturday 13:38 New York time): alert periods start ' +
    'and end, the weekend/late-night service note changes, feeds are too old, and the long caches come due ' +
    '(GTFS re-read daily and re-downloaded after 7 days, station list after 30 days).'),
  corpus('A'), ...WARMUP, ...TIME, logs(),
  note('+6 h: Saturday evening.'),
  advance(6 * HOUR), ...TIME, logs(),
  note('+12 h: Sunday 01:38, late night on a weekend.'),
  advance(6 * HOUR), ...TIME, logs(),
  note('+36 h: Monday 01:38, late night on a weekday. GTFS is re-read from the disk cache (gtfs_refreshed).'),
  advance(DAY), ...TIME, logs(),
  note('+44 h: Monday 09:38, morning rush: no service note.'),
  advance(8 * HOUR), ...TIME, logs(),
  note('+3 days 20 h.'),
  advance(2 * DAY), ...TIME, logs(),
  note('+8 days: the GTFS disk cache is over 7 days old; the download fails (404): gtfs_load_failed, old data keeps being served.'),
  corpus('A-gtfs404'), advance(4 * DAY + 4 * HOUR), ...TIME, logs(),
  note('4 minutes later: the next attempt is only due 5 minutes after a failure.'),
  corpus('A'), advance(4 * MINUTE), ...TIME, logs(),
  note('2 minutes later: downloaded again (gtfs_refreshed).'),
  advance(2 * MINUTE), ...TIME, logs(),
  note('+31 days: the station list is due and answers 503; the stale disk copy is used.'),
  corpus('A-stations503'), advance(23 * DAY), ...TIME, logs(),
  note('An hour and a minute later it is fetched again.'),
  corpus('A'), advance(HOUR + MINUTE), ...TIME, logs()
];

const OTHER_ALERTS = [
  sa({}), sa({ active_only: false }), sa({ severity: 'CRITICAL' }), sa({ category: 'SUSPENSIONS' }),
  sa({ category: 'SUSPENSIONS', active_only: false }), sa({ severity: 'MAJOR', active_only: false }),
  sa({ severity: 'PLANNED', active_only: false }), sa({ category: 'STATION_NOTICES' }),
  sa({ line: '2' }), sa({ line: '5', severity: 'CRITICAL' }), sa({ line: 'S', active_only: false }), sa({ line: 'SIR' }),
  sa({ line: 'A', active_only: false }), sa({ line: 'L', active_only: false }),
  sd({}), sd({ severity: 'CRITICAL' }), sd({ severity: 'MAJOR' }), sd({ line: '2' }), sd({ line: '5' }), sd({ line: 'SIR' }), sd({ line: 'L' }),
  sd({ location: 'st george' }), sd({ location: 'bronx' }),
  ss({}), ss({ line: '2' }), ss({ line: '5' }), ss({ line: 'SIR' }), ss({ line: 'A' })
];
scenarios['alerts-fixture'] = [
  note('Other real alerts: corpus A with the alerts feed replaced by the four-alert MTA sample the TypeScript tests use ' +
    '(2026-09-23). It has what the recorded day lacks: a "Part Suspended" alert (CRITICAL, SUSPENSIONS) split by the MTA ' +
    'into one entity per priority, and alerts whose periods are all over (activePeriod null).'),
  corpus('A-alerts-fixture'), ...WARMUP, ...OTHER_ALERTS, logs(),
  note('87 days later the station notice has ended too (2027-03-22 20:36 New York time).'),
  advance(87 * DAY), ...OTHER_ALERTS, logs()
];

for (const [name, steps] of Object.entries(scenarios)) {
  const file = path.join(outDir, `${name}.jsonl`);
  writeJsonl(file, steps);
  const calls = steps.filter(step => step.op === 'call').length;
  console.log(`${path.relative(REPO, file)}: ${steps.length} steps, ${calls} calls`);
}
