// Records what src/services/mtaService.ts does when a retry and a regular
// refresh of the same feed are in flight at once and their answers arrive in
// the "wrong" order. TestRetryOwnership (retry_test.go) runs the same
// sequences against the Go service and compares.
//
// The module is run unmodified; the clock, the timers, fetch and the console
// are replaced, and a fetch can be held open and answered later.
//
// Run from the repository root (Node 23.6 or later, which runs .ts directly):
//   node internal/feeds/testdata/gen/retry-ownership.mjs
import protobuf from 'protobufjs';
import { writeFileSync } from 'node:fs';
const root = await protobuf.load(['src/schemas/gtfs-realtime.proto', 'src/schemas/nyct-subway.proto']);
const Message = root.lookupType('transit_realtime.FeedMessage');
const START = Date.UTC(2026, 9, 11, 18, 59, 0);
let now = START; Date.now = () => now;
let timers = [];
globalThis.setTimeout = (fn, ms) => { const t = { fn, ms, due: now + ms, cleared: false, fired: false, unref() {} }; timers.push(t); return t; };
globalThis.clearTimeout = t => { if (t) t.cleared = true; };
const settle = async () => { for (let i = 0; i < 20; i++) await new Promise(r => setImmediate(r)); };
async function advance(ms) {
  const time = now + ms;
  for (;;) {
    const due = timers.filter(t => t.ms === 5000 && !t.cleared && !t.fired && t.due <= time).sort((a, b) => a.due - b.due)[0];
    if (!due) break;
    now = due.due; due.fired = true; due.fn(); await settle();
  }
  now = time; await settle();
}
let info = [], errors = []; console.info = l => info.push(l); console.error = (...args) => errors.push(args.join(' '));
const recorded = {};
const seconds = () => Math.floor(now / 1000);
function snapshot(n, timestamp = seconds()) {
  return { header: { gtfsRealtimeVersion: '2.0', timestamp }, entity: Array.from({ length: n }, (_, i) => ({ id: `3-${i}`, tripUpdate: {
    trip: { routeId: '3', tripId: `3-${i}`, startDate: '20261011' },
    stopTimeUpdate: [{ stopId: '635N', stopSequence: 1, arrival: { time: timestamp + 600 } }, { stopId: '601N', stopSequence: 2, arrival: { time: timestamp + 3600 } }] } })) };
}
const response = feed => new Response(Message.encode(Message.fromObject(feed)).finish());
let feed, once = [], requests = 0;
globalThis.fetch = async url => {
  if (!decodeURIComponent(url).endsWith('/gtfs')) return response(snapshot(0));
  requests++;
  if (once.length) return once.shift()();
  return response(feed);
};
const hold = () => { let finish; once.push(() => new Promise(r => { finish = r; })); return v => finish(v); };
const count = d => d.entity.filter(e => e.tripUpdate?.trip.routeId === '3').length;
let n = 0;
async function scenario(name, run) {
  const { fetchMTAData } = await import(`../../../../src/services/mtaService.ts?ownership=${++n}`);
  now = START; timers = []; info = []; errors = []; once = []; requests = 0;
  const seen = [];
  await run(fetchMTAData, seen);
  recorded[name] = { seen: seen.map(String), events: info.map(l => JSON.parse(l).event), errors };
  console.log(name, '\n   seen:', seen.join(', '), '\n   events:', recorded[name].events.join(', ') || '(none)', '\n   errors:', errors.join('; ') || '(none)');
}
const seed = async (fetchMTAData, n) => { feed = snapshot(n); await fetchMTAData(); now += 30000; };

await scenario('a retry answered after a regular refresh is dropped, even with a newer snapshot', async (fetchMTAData, seen) => {
  await seed(fetchMTAData, 20); feed = snapshot(5); await fetchMTAData();
  const finish = hold(); await advance(5000);
  feed = snapshot(22); seen.push(count(await fetchMTAData(true)));
  finish(response(snapshot(19, seconds() + 1))); await advance(0);
  seen.push(count(await fetchMTAData()));
});
await scenario('a retry answered after a regular refresh is dropped, even if that refresh failed', async (fetchMTAData, seen) => {
  await seed(fetchMTAData, 20); feed = snapshot(5); await fetchMTAData();
  const finish = hold(); await advance(5000);
  once.push(() => new Response('down', { status: 503, statusText: 'Service Unavailable' }));
  const held = await fetchMTAData(true); seen.push(count(held), JSON.stringify(held.feedStatus.staleFeeds));
  finish(response(snapshot(21))); await advance(0);
  seen.push(count(await fetchMTAData()));
});
await scenario('a retry answered after its protection ended is dropped', async (fetchMTAData, seen) => {
  feed = snapshot(20, seconds() - 50); await fetchMTAData();
  feed = snapshot(5); seen.push(count(await fetchMTAData(true)));
  const finish = hold(); await advance(5000); await advance(5000);
  seen.push(count(await fetchMTAData()));
  finish(response(snapshot(20))); await advance(0);
  seen.push(count(await fetchMTAData()));
});
await scenario('a regular refresh answered after a retry started is dropped', async (fetchMTAData, seen) => {
  await seed(fetchMTAData, 20); feed = snapshot(5); await fetchMTAData();
  await advance(4900);
  const finish = hold();
  const result = fetchMTAData(true); await settle();
  await advance(100);
  seen.push(`requests=${requests}`);
  finish(response(snapshot(22)));
  seen.push(count(await result));
  await advance(25000);
  seen.push(count(await fetchMTAData()));
});
await scenario('a regular refresh that fails after a retry started is not counted as a failure', async (fetchMTAData, seen) => {
  await seed(fetchMTAData, 20); feed = snapshot(5); await fetchMTAData();
  await advance(4900);
  const finish = hold();
  const result = fetchMTAData(true); await settle();
  await advance(100);
  seen.push(`requests=${requests}`);
  finish(new Response('down', { status: 503, statusText: 'Service Unavailable' }));
  const held = await result;
  seen.push(count(held), JSON.stringify(held.feedStatus.staleFeeds));
});

writeFileSync('internal/feeds/testdata/parity/retry-ownership.json', JSON.stringify(recorded, null, 2) + '\n');
