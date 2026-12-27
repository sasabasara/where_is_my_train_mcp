// Generates random drop-protection scenarios and records what
// src/services/mtaService.ts does with each one, so that the Go service can be
// run through the same scenarios and compared (TestProtectionCases in
// protectioncases_test.go).
//
// A scenario is a first snapshot of one feed and then a few moments at which
// the feed changes and somebody calls fetchMTAData. The snapshots are random:
// trips appear and disappear (often enough to look like a partial feed), trip
// descriptors lose identity fields, trips are canceled or deleted, stops are
// marked SKIPPED / NO_DATA with and without sequence numbers, timestamps go
// forwards, stay or go backwards. For every call the script saves the result
// (or the error), and at the end every line the module logged.
//
// The module is run unmodified, once per scenario. Only its surroundings are
// replaced: the clock, the timers, fetch and the console. Time is virtual: a
// 5-second retry timer fires when the scenario's clock passes it, as it does
// in the Go tests.
//
// Run from the repository root (Node 23.6 or later, which runs .ts directly):
//   node internal/feeds/testdata/gen/protection-cases.mjs
import protobuf from 'protobufjs';
import { writeFileSync } from 'node:fs';
import { gzipSync } from 'node:zlib';

const CASES = 140;
const START = Date.UTC(2026, 9, 11, 18, 59, 0);

const root = await protobuf.load(['src/schemas/gtfs-realtime.proto', 'src/schemas/nyct-subway.proto']);
const Message = root.lookupType('transit_realtime.FeedMessage');
const encodeFeed = feed => Buffer.from(Message.encode(Message.fromObject(feed)).finish());

// --- the module's surroundings ---

let now = START;
Date.now = () => now;

let timers = [];
globalThis.setTimeout = (fn, ms) => {
  const timer = { fn, ms, due: now + ms, cleared: false, fired: false, unref() {} };
  timers.push(timer);
  return timer;
};
globalThis.clearTimeout = timer => { if (timer) timer.cleared = true; };
const settle = async () => { for (let i = 0; i < 12; i++) await new Promise(resolve => setImmediate(resolve)); };
// Move the clock to `time`, firing the retry timers that come due on the way.
// (The 10-second request timers are always cleared before they could fire.)
async function advanceTo(time) {
  for (;;) {
    const due = timers.filter(t => t.ms === 5000 && !t.cleared && !t.fired && t.due <= time).sort((a, b) => a.due - b.due)[0];
    if (!due) break;
    now = due.due;
    due.fired = true;
    due.fn();
    await settle();
  }
  now = time;
}

let info = [], error = [];
console.info = line => { info.push(line); };
console.error = (...args) => { error.push(args.join(' ')); };

let current = null; // the bytes the numbered-line feed serves
let failNext = false; // its next request is answered 503
const emptyFeed = () => encodeFeed({ header: { gtfsRealtimeVersion: '2.0', timestamp: Math.floor(now / 1000) }, entity: [] });
globalThis.fetch = async url => {
  if (!decodeURIComponent(url).endsWith('/gtfs')) return new Response(emptyFeed());
  if (failNext) {
    failNext = false;
    return new Response('down', { status: 503, statusText: 'Service Unavailable' });
  }
  return new Response(current);
};

// --- random snapshots ---

function mulberry32(a) {
  return () => {
    a |= 0; a = a + 0x6D2B79F5 | 0;
    let t = Math.imul(a ^ a >>> 15, 1 | a);
    t = t + Math.imul(t ^ t >>> 7, 61 | t) ^ t;
    return ((t ^ t >>> 14) >>> 0) / 4294967296;
  };
}

function generator(seed) {
  const rand = mulberry32(seed);
  const chance = p => rand() < p;
  const int = (lo, hi) => lo + Math.floor(rand() * (hi - lo + 1));
  const pick = list => list[Math.floor(rand() * list.length)];
  const base = Math.floor(START / 1000);

  function stops() {
    const list = [];
    const n = int(0, 6);
    const step = pick([1, 1, 2]);
    for (let k = 1; k <= n; k++) {
      const stop = {};
      if (chance(0.8)) stop.stopSequence = k * step;
      if (chance(0.85)) stop.stopId = `S${k}`;
      // Some trips are already over, or will be before the scenario ends.
      if (chance(0.8)) stop.arrival = { time: base + int(-200, 2000) };
      if (chance(0.4)) stop.departure = chance(0.2) ? {} : { time: base + int(-200, 2000) };
      if (chance(0.05)) stop.scheduleRelationship = pick(['SCHEDULED', 'SKIPPED', 'NO_DATA']);
      list.push(stop);
    }
    return list;
  }

  function first() {
    const entity = [];
    const n = int(10, 22);
    for (let i = 0; i < n; i++) {
      const trip = { tripId: chance(0.12) && entity.length ? pick(entity).tripUpdate.trip.tripId : `T${i}` };
      if (chance(0.9)) trip.routeId = pick(['1', '1', '2', 'GS']);
      if (chance(0.7)) trip.startDate = pick(['20261011', '20261012']);
      if (chance(0.3)) trip.startTime = pick(['18:00:00', '18:30:00']);
      if (chance(0.1)) trip.scheduleRelationship = pick(['SCHEDULED', 'ADDED', 'UNSCHEDULED', 'CANCELED']);
      if (chance(0.04)) trip.tripId = chance(0.5) ? '' : undefined;
      const e = { id: `e${i}`, tripUpdate: { trip, stopTimeUpdate: stops() } };
      if (chance(0.04)) e.isDeleted = chance(0.5);
      entity.push(e);
    }
    if (chance(0.5)) entity.push({ id: 'v0', vehicle: { trip: { tripId: 'T0' }, stopId: 'S1' } });
    return entity;
  }

  // A later snapshot, derived from the first one. A calm one keeps every trip
  // as it was, give or take an ID: the feed is back to normal.
  function later(firstEntity, keep, calm) {
    const entity = [];
    firstEntity.forEach((source, i) => {
      if (!source.tripUpdate || !chance(keep)) return;
      const e = structuredClone(source);
      const trip = e.tripUpdate.trip;
      if (chance(0.5)) e.id = `q${i}`; // entity IDs are positional in the real feeds
      if (calm) { entity.push(e); return; }
      if (chance(0.3)) delete trip.routeId;
      if (chance(0.05)) trip.routeId = '';
      if (chance(0.3)) delete trip.startDate;
      if (chance(0.12)) trip.startDate = pick(['20261011', '20261012']);
      if (chance(0.1)) trip.startTime = pick(['18:00:00', '18:30:00']);
      if (chance(0.1)) trip.scheduleRelationship = 'CANCELED';
      if (chance(0.05)) trip.scheduleRelationship = 'DELETED';
      if (chance(0.03)) trip.scheduleRelationship = 99; // not in the schema
      if (chance(0.05)) e.isDeleted = true;
      if (chance(0.03)) { entity.push({ id: e.id, isDeleted: true }); return; }
      let list = e.tripUpdate.stopTimeUpdate.filter(() => chance(0.75));
      for (const stop of list) {
        if (chance(0.2)) stop.scheduleRelationship = 'SKIPPED';
        else if (chance(0.15)) stop.scheduleRelationship = 'NO_DATA';
        else if (chance(0.04)) stop.scheduleRelationship = 42; // not in the schema
        else if (chance(0.1)) delete stop.scheduleRelationship;
        if (stop.scheduleRelationship === 'NO_DATA' || chance(0.2)) { delete stop.arrival; delete stop.departure; }
        if (chance(0.25)) delete stop.stopSequence;
        if (chance(0.15)) delete stop.stopId;
      }
      // Markers for stops that the first snapshot did not list.
      for (let extra = int(0, 2); extra > 0; extra--) {
        const stop = {};
        if (chance(0.7)) stop.stopSequence = int(0, 14);
        if (chance(0.7)) stop.stopId = pick(['S1', 'S9', 'X1']);
        if (chance(0.7)) stop.scheduleRelationship = pick(['SKIPPED', 'NO_DATA']);
        if (chance(0.4)) stop.arrival = { time: base + int(0, 2000) };
        list.splice(int(0, list.length), 0, stop);
      }
      if (chance(0.08)) list = list.reverse();
      e.tripUpdate.stopTimeUpdate = list;
      entity.push(e);
    });
    for (let extra = chance(0.3) ? int(1, 3) : 0; extra > 0; extra--) {
      entity.push({ id: `n${extra}`, tripUpdate: { trip: { tripId: `N${extra}`, routeId: pick(['1', '2', '3']) }, stopTimeUpdate: stops() } });
    }
    return entity;
  }

  return { chance, int, pick, first, later };
}

// --- one scenario ---

async function scenario(seed) {
  const g = generator(seed);
  const { fetchMTAData } = await import(`../../../../src/services/mtaService.ts?scenario=${seed}`);
  now = START;
  timers = []; info = []; error = []; failNext = false;
  const steps = [];

  const firstEntity = g.first();
  let timestamp = Math.floor(now / 1000) - g.int(0, 40);
  const feed = entity => encodeFeed({ header: { gtfsRealtimeVersion: '2.0', timestamp }, entity });
  let last = '';
  // One call: move the clock, maybe change the feed or break its next
  // request, call fetchMTAData, and save what it returned.
  async function step(at, bytes, force, fail) {
    await advanceTo(START + at * 1000);
    if (bytes) current = bytes;
    if (fail) failNext = true;
    const recorded = { at, feed: bytes ? bytes.toString('base64') : null, force, fail };
    try {
      const data = await fetchMTAData(force);
      const result = JSON.stringify({ entity: data.entity, feedStatus: data.feedStatus });
      // Most calls return what the previous call returned; say so instead of repeating it.
      if (result === last) recorded.same = true;
      else recorded.result = JSON.parse(last = result);
    } catch (e) {
      recorded.error = e.message;
      last = '';
    }
    await settle();
    steps.push(recorded);
  }

  await step(0, feed(firstEntity), false, false);
  let at = 30;
  // Whether a drop is being held back right now, going by the log.
  const holding = () => info.filter(line => line.includes('"protected":true')).length >
    info.filter(line => /feed_recovered|feed_protection_expired/.test(line)).length;
  for (let n = g.int(3, 7); n > 0; n--) {
    const held = holding();
    let bytes = null;
    if (g.chance(held ? 0.8 : 0.65)) {
      const second = Math.floor((START + at * 1000) / 1000);
      const kind = g.pick(held ? ['newer', 'newer', 'newer', 'newer', 'same', 'older'] : ['newer', 'newer', 'newer', 'same', 'older']);
      if (kind === 'newer') timestamp = Math.max(timestamp + 1, second - g.int(0, 2));
      if (kind === 'older') timestamp -= g.int(1, 30);
      // While a drop is being held back, the feed often comes back whole.
      const calm = held && g.chance(0.5);
      bytes = feed(g.later(firstEntity, calm ? 1 : g.pick([0.15, 0.15, 0.3, 0.3, 0.5, 0.85, 1]), calm));
    }
    // A broken request during a hold is usually left for the retry to run into.
    const fail = g.chance(held ? 0.3 : 0.1);
    await step(at, bytes, fail && held ? g.chance(0.1) : g.chance(0.4), fail);
    at += g.pick(holding() ? [1, 2, 3, 4, 5, 6, 10] : [1, 2, 3, 5, 5, 6, 10, 15, 25, 30]);
  }
  return { seed, steps, info, error };
}

const lines = [];
const events = {};
for (let seed = 1; seed <= CASES; seed++) {
  const recorded = await scenario(seed);
  for (const line of recorded.info) {
    const event = JSON.parse(line).event;
    events[event] = (events[event] ?? 0) + 1;
  }
  lines.push(JSON.stringify(recorded));
}
writeFileSync('internal/feeds/testdata/parity/protection-cases.jsonl.gz', gzipSync(lines.join('\n') + '\n', { level: 9 }));
console.log(`${CASES} scenarios, ${lines.reduce((n, l) => n + JSON.parse(l).steps.length, 0)} calls`);
console.log(events);
