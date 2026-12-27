// Records the log lines that src/services/mtaService.ts writes during a scripted
// drop / retry / recovery / expiry sequence, so that the Go service can be
// checked against them line for line (TestProtectionLogParity in
// logparity_test.go replays the same script).
//
// The module is run unmodified. Only its surroundings are replaced: the clock,
// the timers (so the 5-second retry fires when the script says), fetch and the
// console.
//
// Run from the repository root (Node 23.6 or later, which runs .ts directly):
//   node internal/feeds/testdata/gen/protection-logs.mjs
import protobuf from 'protobufjs';
import { writeFileSync } from 'node:fs';

const root = await protobuf.load(['src/schemas/gtfs-realtime.proto', 'src/schemas/nyct-subway.proto']);
const Message = root.lookupType('transit_realtime.FeedMessage');

// The clock.
let now = Date.UTC(2026, 9, 11, 18, 59, 0);
Date.now = () => now;
const seconds = () => Math.floor(now / 1000);

// The timers: nothing fires unless the script fires it.
const timers = [];
globalThis.setTimeout = (fn, ms) => {
  const timer = { fn, ms, cleared: false, unref() {} };
  timers.push(timer);
  return timer;
};
globalThis.clearTimeout = timer => { if (timer) timer.cleared = true; };
const settle = async () => { for (let i = 0; i < 20; i++) await new Promise(resolve => setImmediate(resolve)); };
async function fireRetry() {
  const pending = timers.filter(t => t.ms === 5000 && !t.cleared && !t.fired);
  if (pending.length !== 1) throw new Error(`${pending.length} retry timers pending, expected 1`);
  pending[0].fired = true;
  pending[0].fn();
  await settle();
}

// The console.
const info = [], error = [];
console.info = line => { info.push(line); };
console.error = (...args) => { error.push(args.join(' ')); };

// The MTA: `feeds` by resource name, an empty feed otherwise; `failing` answer 503.
const feeds = new Map();
const failing = new Set();
let failNext = false;
const feedName = url => decodeURIComponent(url).split('/').pop();
globalThis.fetch = async url => {
  if (failNext) { failNext = false; throw new Error('network down'); }
  if (failing.has(feedName(url))) return new Response('down', { status: 503, statusText: 'Service Unavailable' });
  return new Response(Message.encode(Message.fromObject(feeds.get(feedName(url)) ?? snapshot([]))).finish());
};

// Same shape as feedProtection.test.ts, plus trips that have no route_id.
function snapshot(routes, withoutRoute = 0) {
  const timestamp = seconds();
  const stops = () => [
    { stopId: '635N', stopSequence: 1, arrival: { time: timestamp + 600 } },
    { stopId: '601N', stopSequence: 2, arrival: { time: timestamp + 3600 } }
  ];
  return { header: { gtfsRealtimeVersion: '2.0', timestamp }, entity: [
    ...routes.flatMap(([routeId, n]) => Array.from({ length: n }, (_, i) => ({ id: `${routeId}-${i}`,
      tripUpdate: { trip: { routeId, tripId: `${routeId}-${i}`, startDate: '20261011' }, stopTimeUpdate: stops() } }))),
    ...Array.from({ length: withoutRoute }, (_, i) => ({ id: `none-${i}`,
      tripUpdate: { trip: { tripId: `none-${i}` }, stopTimeUpdate: stops() } }))
  ] };
}

const { fetchMTAData } = await import('../../../../src/services/mtaService.ts');
const at = offsetSeconds => { now = Date.UTC(2026, 9, 11, 18, 59, 0) + offsetSeconds * 1000; };

// The script. Keep in step with TestProtectionLogParity.
// 0s: a first snapshot. Lines are listed out of order on purpose: the logged
// counts put number-like names first.
feeds.set('gtfs', snapshot([['GS', 4], ['6', 30], ['3', 20], ['6X', 2]], 1));
await fetchMTAData();
// 30s: the 3 collapses. Detected, protected.
at(30);
feeds.set('gtfs', snapshot([['GS', 4], ['6', 30], ['3', 5], ['6X', 2]], 1));
await fetchMTAData();
// 35s: the retry sees the same snapshot again: short.
at(35);
await fireRetry();
// 40s: a forced refresh sees the trains back: recovered.
at(40);
feeds.set('gtfs', snapshot([['GS', 4], ['6', 30], ['3', 19], ['6X', 2]], 1));
await fetchMTAData(true);
// 70s: another collapse, and at 75s the retry fails.
at(70);
feeds.set('gtfs', snapshot([['GS', 4], ['6', 30], ['3', 2], ['6X', 2]]));
await fetchMTAData();
at(75);
failNext = true;
await fireRetry();
// 100s: the deadline. The reduced snapshot is accepted.
at(100);
await fetchMTAData();
// 161s: a drop when the previous data is too old to hold back: logged, not protected.
at(161);
feeds.set('gtfs', snapshot([['GS', 4], ['6', 10], ['3', 2], ['6X', 2]]));
await fetchMTAData();
// 191s: one feed is down.
at(191);
failing.add('gtfs-l');
await fetchMTAData();

writeFileSync('internal/feeds/testdata/parity/protection-logs.json', JSON.stringify({ info, error }, null, 2) + '\n');
console.log(info.join('\n'));
console.log(error.join('\n'));
