#!/usr/bin/env node
// What the raw MTA data says, worked out without the server: no import from dist/ and none of the
// server's logic, only protobufjs with the proto schema files and the corpus's recorded files.
// Modelled on scripts/audit-live.mjs (its independent recomputation of arrivals, lines 50-139).
//
//   node internal/difftest/oracle/audit.mjs CORPUS [CORPUS...]
//
// For each corpus it writes
//   testdata/audit/<corpus>.json.gz       for every parent station: the member stop IDs of its
//                                         complex and every arrival the feeds predict there at the
//                                         capture time; and the recorded elevator/escalator outages
//   testdata/scripts/audit-<corpus>.jsonl.gz   the calls the audit makes (the same ones for the
//                                         TypeScript oracle and for the Go server)
//
// The rules for an expected arrival (from audit-live.mjs):
//   - the entity is not deleted and has a trip update; the trip is not CANCELED or DELETED
//   - the stop is not SKIPPED or NO_DATA
//   - the stop is not the trip's terminal: the last not-skipped stop that static GTFS knows
//     (or simply the last not-skipped stop when it knows none of them)
//   - its time (arrival, else departure) is a number and not more than 30 s before the capture time
// Arrivals at a station are those at the platforms of every station in its complex (same
// complex_id in the MTA station list), ordered by time.
import path from 'node:path';
import zlib from 'node:zlib';
import fs from 'node:fs';
import { FEEDS, TESTDATA, SCRIPTS_DIR, REPO, loadCorpus, decodeFeed, writeJsonl } from './lib.mjs';

const PAST_GRACE_MS = 30_000;

/** The files of a plain zip archive (as record.mjs writes it), without a zip library. */
function unzip(buf) {
  const files = {};
  let at = 0;
  while (buf.readUInt32LE(at) === 0x04034b50) {
    const method = buf.readUInt16LE(at + 8);
    const compressedSize = buf.readUInt32LE(at + 18);
    const nameLength = buf.readUInt16LE(at + 26), extraLength = buf.readUInt16LE(at + 28);
    const name = buf.toString('utf8', at + 30, at + 30 + nameLength);
    const start = at + 30 + nameLength + extraLength;
    const data = buf.subarray(start, start + compressedSize);
    if (method !== 0 && method !== 8) throw new Error(`zip entry ${name}: unsupported compression method ${method}`);
    files[name] = method === 8 ? zlib.inflateRawSync(data) : Buffer.from(data);
    at = start + compressedSize;
  }
  return files;
}

/** Rows of a CSV file as objects keyed by the header line; fields may be quoted. */
function csv(text) {
  const split = line => {
    const fields = [];
    let field = '', quoted = false;
    for (let i = 0; i < line.length; i++) {
      const ch = line[i];
      if (ch === '"') {
        if (quoted && line[i + 1] === '"') { field += '"'; i++; } else quoted = !quoted;
      } else if (ch === ',' && !quoted) {
        fields.push(field.trim());
        field = '';
      } else field += ch;
    }
    fields.push(field.trim());
    return fields;
  };
  const lines = text.replace(/\r/g, '').split('\n').filter(line => line.trim() !== '');
  const header = split(lines[0]);
  return lines.slice(1).map(line => {
    const values = split(line);
    return Object.fromEntries(header.map((name, i) => [name, values[i] ?? '']));
  });
}

async function audit(corpusName) {
  const corpus = loadCorpus(corpusName);
  const snapshotTime = corpus.capturedAt;

  const stops = csv(unzip(corpus.body('gtfs'))['stops.txt'].toString('utf8'));
  const known = new Set(stops.map(s => s.stop_id));
  const parents = stops.filter(s => s.location_type === '1');
  const rows = JSON.parse(corpus.body('stations').toString('utf8'));
  const rowById = new Map(rows.map(r => [r.gtfs_stop_id, r]));
  const outages = JSON.parse(corpus.body('outages').toString('utf8'));

  // Every arrival the feeds predict, by the rules above
  const rawArrivals = [];
  const tally = { entities: 0, tripUpdates: 0, canceled: 0, skippedStops: 0, noDataStops: 0, terminals: 0, past: 0, untimed: 0 };
  for (const feed of Object.keys(FEEDS)) {
    const response = corpus.get(FEEDS[feed]);
    if (response.status !== 200) throw new Error(`corpus ${corpus.name}: feed ${feed} was not recorded with status 200; audit a healthy corpus`);
    const raw = await decodeFeed(response.body);
    for (const entity of raw.entity) {
      tally.entities++;
      const update = entity.tripUpdate;
      if (entity.isDeleted || !update?.trip) continue;
      tally.tripUpdates++;
      if (['CANCELED', 'DELETED'].includes(update.trip.scheduleRelationship)) { tally.canceled++; continue; }
      const serving = (update.stopTimeUpdate ?? []).filter(s => s.scheduleRelationship !== 'SKIPPED');
      const terminal = serving.findLast(s => known.has(s.stopId)) ?? serving.at(-1);
      for (const stop of update.stopTimeUpdate ?? []) {
        if (stop.scheduleRelationship === 'SKIPPED') tally.skippedStops++;
        if (stop.scheduleRelationship === 'NO_DATA') tally.noDataStops++;
        if (stop === terminal) tally.terminals++;
        if (stop === terminal || ['SKIPPED', 'NO_DATA'].includes(stop.scheduleRelationship)) continue;
        const time = Number(stop.arrival?.time ?? stop.departure?.time) * 1000;
        if (!Number.isFinite(time)) { tally.untimed++; continue; }
        if (time < snapshotTime - PAST_GRACE_MS) { tally.past++; continue; }
        rawArrivals.push({ stopId: stop.stopId, tripId: update.trip.tripId, routeId: update.trip.routeId, time });
      }
    }
  }
  const byParent = new Map();
  for (const arrival of rawArrivals) {
    const parent = arrival.stopId?.replace(/[NS]$/, '');
    if (!byParent.has(parent)) byParent.set(parent, []);
    byParent.get(parent).push(arrival);
  }

  const stations = parents.map(station => {
    const row = rowById.get(station.stop_id);
    const members = row ? rows.filter(r => r.complex_id === row.complex_id).map(r => r.gtfs_stop_id) : [station.stop_id];
    // In feed order, then by time: Array.prototype.sort is stable, so ties keep feed order
    const expected = rawArrivals.filter(a => members.includes(a.stopId?.replace(/[NS]$/, ''))).sort((a, b) => a.time - b.time);
    return {
      stopId: station.stop_id,
      name: station.stop_name,
      lat: Number(station.stop_lat),
      lon: Number(station.stop_lon),
      members,
      arrivals: expected.map(a => [a.stopId, a.tripId, a.routeId, a.time])
    };
  });

  const out = {
    corpus: corpus.name,
    capturedAt: snapshotTime,
    pastGraceMs: PAST_GRACE_MS,
    arrivalFields: ['stopId', 'tripId', 'routeId', 'time'],
    tally: { ...tally, arrivals: rawArrivals.length, arrivalsAtStations: [...byParent].filter(([p]) => known.has(p)).reduce((n, [, list]) => n + list.length, 0) },
    stations,
    outages: outages.map(o => ({ equipment: o.equipment, station: o.station }))
  };
  const auditFile = path.join(TESTDATA, 'audit', `${corpus.name}.json.gz`);
  fs.mkdirSync(path.dirname(auditFile), { recursive: true });
  fs.writeFileSync(auditFile, zlib.gzipSync(Buffer.from(JSON.stringify(out) + '\n'), { level: 9 }));

  // The calls of the audit, in audit-live.mjs's order. "station" / "equipment" say what a call is about.
  const call = (tool, args, tag, about) => ({ op: 'call', tool, args, tag, ...about });
  const script = [{ op: 'note', text: `Independent audit of corpus ${corpus.name}: the answers are checked against testdata/audit/${corpus.name}.json.gz (TestIndependentAudit), not only against the TypeScript server.` },
    { op: 'corpus', name: corpus.name }];
  for (const s of stations) {
    const about = { station: s.stopId };
    script.push(call('next_trains', { stop_id: s.stopId, limit: 10 }, 'audit.arrivals', about));
    for (const direction of ['N', 'S']) script.push(call('next_trains', { stop_id: s.stopId, direction, limit: 10 }, `audit.${direction}`, about));
    script.push(call('find_station', { query: s.name }, 'audit.find', about));
    script.push(call('station_transfers', { stop_id: s.stopId }, 'audit.transfers', about));
    script.push(call('nearest_station', { lat: s.lat, lon: s.lon, radius: 100, limit: 20 }, 'audit.nearest', about));
  }
  for (const o of out.outages) {
    script.push(call('elevator_and_escalator_status', { station: o.station, outage_type: 'all' }, 'audit.outage', { equipment: o.equipment }));
  }
  script.push({ op: 'logs' });
  const scriptFile = path.join(SCRIPTS_DIR, `audit-${corpus.name}.jsonl.gz`);
  writeJsonl(scriptFile, script);

  const withTrains = stations.filter(s => s.arrivals.length > 0).length;
  console.log(`${corpus.name}: ${stations.length} stations (${withTrains} with expected arrivals), ${rawArrivals.length} expected arrivals from ${tally.tripUpdates} trip updates ` +
    `(${tally.canceled} canceled, ${tally.terminals} terminal stops, ${tally.skippedStops} skipped, ${tally.noDataStops} no-data, ${tally.past} past, ${tally.untimed} untimed), ${out.outages.length} outages`);
  console.log(`  ${path.relative(REPO, auditFile)} (${fs.statSync(auditFile).size} bytes), ${path.relative(REPO, scriptFile)} (${script.filter(s => s.op === 'call').length} calls)`);
}

const names = process.argv.slice(2);
if (names.length === 0) {
  console.error('usage: audit.mjs CORPUS [CORPUS...]');
  process.exit(2);
}
for (const name of names) await audit(name);
