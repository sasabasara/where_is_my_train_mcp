// Generates internal/stations/testdata/golden/loader.json.gz (gzipped JSON) and the inputs in testdata/scenario/.
//
//   node internal/stations/testdata/gen/scenario.mjs   (cwd = repository root, after `npm run build`)
//
// Each scenario drives the TypeScript loaders (ensureDataLoaded, ensureStationInfoLoaded) through
// a list of steps with a fake clock, a fake fetch and a temporary cache directory, and records
// what every step did: the result, the log lines, the URLs fetched and the state afterwards.
// The Go test (loader_golden_test.go) replays the same steps and requires the same record.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import util from 'node:util';
import zlib from 'node:zlib';
import crypto from 'node:crypto';
import { pathToFileURL } from 'node:url';

const repo = process.cwd();
const testdata = path.join(repo, 'internal/stations/testdata');
const scenarioDir = path.join(testdata, 'scenario');
fs.mkdirSync(scenarioDir, { recursive: true });

// ------------------------------------------------------------------ inputs
// Two small GTFS sets. A is the fixture of the TypeScript tests; B renames a station and adds one.
const stopsA = fs.readFileSync(path.join(testdata, 'fixtures/stops.txt'), 'utf-8');
const stopsB = stopsA.replace('R16,Times Sq-42 St', 'R16,Times Square-42 St') + 'Z99,Golden Test Av,40.700000,-73.900000,1,\nZ99N,Golden Test Av,40.700000,-73.900000,,Z99\n';
const transfersA = 'from_stop_id,to_stop_id,transfer_type,min_transfer_time\n127,725,2,180\n725,127,2,180\n127,902,2,180\n';
const transfersB = transfersA + 'R16,Z99,2,300\n';
const routesA = 'route_id,agency_id,route_short_name,route_long_name,route_desc,route_type,route_url,route_color,route_text_color,route_sort_order\n' +
  'A,MTA NYCT,A,8 Avenue Express,"Trains operate between Inwood-207 St, Manhattan and Far Rockaway-Mott Av, Queens at all times.",1,https://www.mta.info/schedules/subway/a-train,0062CF,FFFFFF,1\n' +
  'GS,MTA NYCT,S,42 St Shuttle,"Operates in Manhattan between Grand Central and Times Sq.",1,,6D6E71,FFFFFF,17\n';
const routesB = routesA + '7X,MTA NYCT,7X,Flushing Express,,1,,9A38A1,FFFFFF,27\n';

// A minimal zip writer (no dependency): stored or deflated entries
function zip(entries, { deflate = false } = {}) {
  const locals = [], centrals = [];
  let offset = 0;
  for (const [name, content] of entries) {
    const data = Buffer.from(content);
    const body = deflate ? zlib.deflateRawSync(data) : data;
    const nameBytes = Buffer.from(name);
    const local = Buffer.alloc(30);
    local.writeUInt32LE(0x04034b50, 0);
    local.writeUInt16LE(20, 4);
    local.writeUInt16LE(0, 6);
    local.writeUInt16LE(deflate ? 8 : 0, 8);
    local.writeUInt32LE(0x5a210000, 10); // 1 Jan 2025, midnight
    local.writeUInt32LE(zlib.crc32(data), 14);
    local.writeUInt32LE(body.length, 18);
    local.writeUInt32LE(data.length, 22);
    local.writeUInt16LE(nameBytes.length, 26);
    const central = Buffer.alloc(46);
    central.writeUInt32LE(0x02014b50, 0);
    central.writeUInt16LE(20, 4);
    central.writeUInt16LE(20, 6);
    local.copy(central, 8, 6, 30); // flags .. extra length
    central.writeUInt32LE(offset, 42);
    locals.push(local, nameBytes, body);
    centrals.push(central, nameBytes);
    offset += 30 + nameBytes.length + body.length;
  }
  const centralSize = centrals.reduce((n, b) => n + b.length, 0);
  const end = Buffer.alloc(22);
  end.writeUInt32LE(0x06054b50, 0);
  end.writeUInt16LE(entries.length, 8);
  end.writeUInt16LE(entries.length, 10);
  end.writeUInt32LE(centralSize, 12);
  end.writeUInt32LE(offset, 16);
  return Buffer.concat([...locals, ...centrals, end]);
}

const fixtureRows = JSON.parse(fs.readFileSync(path.join(testdata, 'fixtures/stations.json'), 'utf-8'));
const rowsB = fixtureRows.map(r => (r.gtfs_stop_id === 'R16' ? { ...r, stop_name: 'Times Square-42 St', daytime_routes: 'N Q R W Z' } : r));
const inputs = {
  'gtfs_a.zip': zip([['stops.txt', stopsA], ['transfers.txt', transfersA], ['routes.txt', routesA]]),
  'gtfs_b.zip': zip([['agency.txt', 'agency_id\nMTA NYCT\n'], ['routes.txt', routesB], ['stops.txt', stopsB], ['transfers.txt', transfersB]], { deflate: true }),
  'gtfs_no_routes.zip': zip([['stops.txt', stopsB], ['transfers.txt', transfersB]]),
  'gtfs_no_transfers.zip': zip([['stops.txt', stopsA], ['routes.txt', routesB]]),
  'gtfs_empty_stops.zip': zip([['stops.txt', 'stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\n'], ['transfers.txt', transfersA], ['routes.txt', routesA]]),
  'gtfs_twice.zip': zip([['stops.txt', stopsA], ['transfers.txt', transfersA], ['routes.txt', routesA], ['stops.txt', stopsB]]),
  'gtfs_escaping.zip': zip([['stops.txt', stopsA], ['transfers.txt', transfersA], ['routes.txt', routesA], ['../evil.txt', 'x']]),
  'gtfs_subfolder.zip': zip([['gtfs/stops.txt', stopsA], ['gtfs/transfers.txt', transfersA], ['gtfs/routes.txt', routesA]]),
  'not_a_zip.zip': Buffer.from('<html>Service Unavailable</html>'),
  // The station list as an API would send it: indented, keys in another order, extra and numeric keys
  'stations_a.json': Buffer.from(JSON.stringify(fixtureRows.map((r, i) => ({ ':@computed_region': String(i), ...r, 10: 'ten', 2: 'two', georeference: { type: 'Point', coordinates: [Number(r.gtfs_longitude), Number(r.gtfs_latitude)] } })), null, 2)),
  'stations_b.json': Buffer.from('\ufeff' + JSON.stringify(rowsB)),
  'stations_empty.json': Buffer.from('[]'),
  'stations_object.json': Buffer.from('{"error":true,"message":"Not found"}'),
  'stations_garbage.json': Buffer.from('<html>502 Bad Gateway</html>'),
  'stations_null_row.json': Buffer.from('[null]')
};
for (const [name, content] of Object.entries(inputs)) fs.writeFileSync(path.join(scenarioDir, name), content);
for (const [name, content] of Object.entries({ 'stops_a.txt': stopsA, 'stops_b.txt': stopsB, 'transfers_a.txt': transfersA, 'routes_a.txt': routesA })) {
  fs.writeFileSync(path.join(scenarioDir, name), content);
}
const rowsA = JSON.stringify(fixtureRows);

// ------------------------------------------------------------------ scenarios
const MIN = 60_000, HOUR = 60 * MIN, DAY = 24 * HOUR;
// Steps:
//   { op: 'file', path, content }         write a cache file; "{now-N}" in content is the clock minus N ms
//   { op: 'copy', path, from }            write a cache file from testdata/scenario/<from>
//   { op: 'remove', path }   { op: 'chmod', path, mode }
//   { op: 'advance', ms }
//   { op: 'http', gtfs?, stations? }      how fetch answers from now on: 'file:<name>', 'status:<code>', 'down'
//   { op: 'ensureData', parallel? }       ensureDataLoaded(), from `parallel` callers at once
//   { op: 'ensureStations', parallel? }   ensureStationInfoLoaded()
//   runtime: true on a step: its error texts come from Node itself (file system, zip, JSON); only
//   the part before the text is compared.
const gtfsCache = (set, age) => [
  { op: 'copy', path: 'gtfs_regular/stops.txt', from: `stops_${set}.txt` },
  { op: 'copy', path: 'gtfs_regular/transfers.txt', from: 'transfers_a.txt' },
  { op: 'copy', path: 'gtfs_regular/routes.txt', from: 'routes_a.txt' },
  { op: 'file', path: 'gtfs_regular/.timestamp', content: `{now-${age}}` }
];
const stationsCache = (rows, age) => ({ op: 'file', path: 'stations/stations.json', content: `{"fetchedAt":{now-${age}},"rows":${rows}}` });

const scenarios = [
  { name: 'GTFS: first load from a fresh disk cache', steps: [
    ...gtfsCache('a', HOUR), { op: 'ensureData' }, { op: 'ensureData' }] },
  { name: 'GTFS: first load without a cache downloads and extracts', steps: [
    { op: 'http', gtfs: 'file:gtfs_a.zip' }, { op: 'ensureData' }, { op: 'ensureData' }] },
  { name: 'GTFS: a deflated zip with other files in another order', steps: [
    { op: 'http', gtfs: 'file:gtfs_b.zip' }, { op: 'ensureData' }] },
  { name: 'GTFS: first load fails, every call tries again, then succeeds', steps: [
    { op: 'http', gtfs: 'status:503' }, { op: 'ensureData' }, { op: 'ensureData' },
    { op: 'http', gtfs: 'status:404' }, { op: 'ensureData' },
    { op: 'http', gtfs: 'file:gtfs_a.zip' }, { op: 'ensureData' }, { op: 'ensureData' }] },
  { name: 'GTFS: the server is unreachable', steps: [
    { op: 'http', gtfs: 'down' }, { op: 'ensureData', runtime: true }] },
  { name: 'GTFS: daily re-check reads the cache again', steps: [
    ...gtfsCache('a', 0), { op: 'ensureData' },
    { op: 'copy', path: 'gtfs_regular/stops.txt', from: 'stops_b.txt' },
    { op: 'advance', ms: DAY - 1 }, { op: 'ensureData' },
    { op: 'advance', ms: 1 }, { op: 'ensureData' }, { op: 'ensureData' },
    { op: 'advance', ms: DAY }, { op: 'ensureData' }] },
  { name: 'GTFS: expired cache downloads; a failed refresh keeps the data and waits five minutes', steps: [
    ...gtfsCache('a', 7 * DAY - HOUR), { op: 'ensureData' },
    { op: 'http', gtfs: 'status:503' },
    { op: 'advance', ms: DAY }, { op: 'ensureData' }, { op: 'ensureData' },
    { op: 'advance', ms: 5 * MIN - 1 }, { op: 'ensureData' },
    { op: 'advance', ms: 1 }, { op: 'ensureData' },
    { op: 'http', gtfs: 'file:gtfs_b.zip' },
    { op: 'advance', ms: 5 * MIN }, { op: 'ensureData' }, { op: 'ensureData' },
    { op: 'advance', ms: DAY }, { op: 'ensureData' }] },
  { name: 'GTFS: a week-old cache is exactly expired', steps: [
    ...gtfsCache('a', 7 * DAY - 1), { op: 'ensureData' },
    { op: 'http', gtfs: 'file:gtfs_b.zip' },
    { op: 'advance', ms: DAY }, { op: 'ensureData' }] },
  { name: 'GTFS: concurrent callers share one download', steps: [
    { op: 'http', gtfs: 'file:gtfs_a.zip' }, { op: 'ensureData', parallel: 5 }] },
  { name: 'GTFS: concurrent callers share one failure', steps: [
    { op: 'http', gtfs: 'status:500' }, { op: 'ensureData', parallel: 4 }, { op: 'ensureData', parallel: 2 }] },
  { name: 'GTFS: concurrent callers share one refresh', steps: [
    ...gtfsCache('a', 0), { op: 'ensureData' },
    { op: 'advance', ms: DAY }, { op: 'ensureData', parallel: 6 }] },
  { name: 'GTFS: a .timestamp without a number counts as fresh', steps: [
    ...gtfsCache('a', 0), { op: 'file', path: 'gtfs_regular/.timestamp', content: 'yesterday' }, { op: 'ensureData' },
    { op: 'advance', ms: 30 * DAY }, { op: 'ensureData' }] },
  { name: 'GTFS: an empty .timestamp counts as fresh', steps: [
    ...gtfsCache('b', 0), { op: 'file', path: 'gtfs_regular/.timestamp', content: '' }, { op: 'ensureData' }] },
  { name: 'GTFS: .timestamp is read with parseInt', steps: [
    ...gtfsCache('a', 0), { op: 'file', path: 'gtfs_regular/.timestamp', content: '  {now-1000}.75 ms\n' }, { op: 'ensureData' },
    { op: 'file', path: 'gtfs_regular/.timestamp', content: '0x10' }, { op: 'http', gtfs: 'file:gtfs_b.zip' },
    { op: 'advance', ms: DAY }, { op: 'ensureData' }] },
  { name: 'GTFS: a cache file is missing', steps: [
    ...gtfsCache('a', 0), { op: 'remove', path: 'gtfs_regular/transfers.txt' },
    { op: 'http', gtfs: 'file:gtfs_b.zip' }, { op: 'ensureData' }] },
  { name: 'GTFS: no .timestamp', steps: [
    ...gtfsCache('a', 0), { op: 'remove', path: 'gtfs_regular/.timestamp' },
    { op: 'http', gtfs: 'status:502' }, { op: 'ensureData' }] },
  { name: 'GTFS: zip without routes.txt', steps: [
    { op: 'http', gtfs: 'file:gtfs_no_routes.zip' }, { op: 'ensureData', runtime: true },
    { op: 'http', gtfs: 'file:gtfs_a.zip' }, { op: 'ensureData' }] },
  { name: 'GTFS: a file left over from a failed download is used by the next one', steps: [
    { op: 'http', gtfs: 'file:gtfs_no_transfers.zip' }, { op: 'ensureData', runtime: true },
    { op: 'http', gtfs: 'file:gtfs_no_routes.zip' }, { op: 'ensureData' }] },
  { name: 'GTFS: zip with the files in a folder', steps: [
    { op: 'http', gtfs: 'file:gtfs_subfolder.zip' }, { op: 'ensureData', runtime: true }] },
  { name: 'GTFS: stops.txt with no rows is cached and fails until the cache expires', steps: [
    { op: 'http', gtfs: 'file:gtfs_empty_stops.zip' }, { op: 'ensureData' }, { op: 'ensureData' },
    { op: 'advance', ms: 7 * DAY - 1 }, { op: 'ensureData' },
    { op: 'http', gtfs: 'file:gtfs_a.zip' }, { op: 'advance', ms: 1 }, { op: 'ensureData' }] },
  { name: 'GTFS: stops.txt with no rows on refresh keeps the data', steps: [
    ...gtfsCache('a', 7 * DAY - HOUR), { op: 'ensureData' },
    { op: 'http', gtfs: 'file:gtfs_empty_stops.zip' }, { op: 'advance', ms: DAY }, { op: 'ensureData' },
    { op: 'advance', ms: 5 * MIN }, { op: 'ensureData' }] },
  { name: 'GTFS: the same file twice in the zip: the last one counts', steps: [
    { op: 'http', gtfs: 'file:gtfs_twice.zip' }, { op: 'ensureData' }] },
  { name: 'GTFS: a zip with a path-escaping entry is refused', steps: [
    { op: 'http', gtfs: 'file:gtfs_escaping.zip' }, { op: 'ensureData' }] },
  { name: 'GTFS: the response is not a zip', steps: [
    { op: 'http', gtfs: 'file:not_a_zip.zip' }, { op: 'ensureData', runtime: true }] },
  { name: 'GTFS: 204 No Content', steps: [
    { op: 'http', gtfs: 'status:204' }, { op: 'ensureData' }] },
  { name: 'GTFS: a cached file is a directory', steps: [
    ...gtfsCache('a', 0), { op: 'remove', path: 'gtfs_regular/routes.txt' }, { op: 'file', path: 'gtfs_regular/routes.txt/x', content: '' },
    { op: 'ensureData', runtime: true }] },

  { name: 'Stations: fresh cache', steps: [
    stationsCache(rowsA, DAY), { op: 'ensureStations' }, { op: 'ensureStations' }] },
  { name: 'Stations: no cache: fetch, use and write the cache', steps: [
    { op: 'http', stations: 'file:stations_a.json' }, { op: 'ensureStations' }, { op: 'ensureStations' },
    { op: 'advance', ms: 30 * DAY - 1 }, { op: 'ensureStations' },
    { op: 'http', stations: 'file:stations_b.json' }, { op: 'advance', ms: 1 }, { op: 'ensureStations' }] },
  { name: 'Stations: expired cache and a failed fetch: stale rows, retry in an hour', steps: [
    stationsCache(rowsA, 30 * DAY), { op: 'http', stations: 'status:500' }, { op: 'ensureStations' }, { op: 'ensureStations' },
    { op: 'advance', ms: HOUR - 1 }, { op: 'ensureStations' },
    { op: 'advance', ms: 1 }, { op: 'ensureStations' },
    { op: 'http', stations: 'file:stations_b.json' }, { op: 'advance', ms: HOUR }, { op: 'ensureStations' }, { op: 'ensureStations' }] },
  { name: 'Stations: no cache and a failed fetch: nothing loaded, retry in an hour', steps: [
    { op: 'http', stations: 'status:429' }, { op: 'ensureStations' }, { op: 'ensureStations' },
    { op: 'http', stations: 'file:stations_a.json' }, { op: 'advance', ms: HOUR }, { op: 'ensureStations' }] },
  { name: 'Stations: the server is unreachable', steps: [
    stationsCache(rowsA, 40 * DAY), { op: 'http', stations: 'down' }, { op: 'ensureStations', runtime: true }] },
  { name: 'Stations: the cache turns 30 days old while the server runs', steps: [
    stationsCache(rowsA, 30 * DAY - HOUR), { op: 'ensureStations' },
    { op: 'http', stations: 'file:stations_b.json' },
    { op: 'advance', ms: HOUR - 1 }, { op: 'ensureStations' },
    { op: 'advance', ms: 1 }, { op: 'ensureStations' }] },
  { name: 'Stations: an empty list is refused', steps: [
    stationsCache(rowsA, 31 * DAY), { op: 'http', stations: 'file:stations_empty.json' }, { op: 'ensureStations' }] },
  { name: 'Stations: an object instead of a list is refused', steps: [
    { op: 'http', stations: 'file:stations_object.json' }, { op: 'ensureStations' }] },
  { name: 'Stations: a body that is not JSON', steps: [
    stationsCache(rowsA, 31 * DAY), { op: 'http', stations: 'file:stations_garbage.json' }, { op: 'ensureStations', runtime: true }] },
  { name: 'Stations: a list with a null row', steps: [
    stationsCache(rowsA, 31 * DAY), { op: 'http', stations: 'file:stations_null_row.json' }, { op: 'ensureStations', runtime: true }] },
  { name: 'Stations: concurrent callers share one fetch', steps: [
    { op: 'http', stations: 'file:stations_a.json' }, { op: 'ensureStations', parallel: 5 }] },
  { name: 'Stations: concurrent callers share one failed fetch', steps: [
    { op: 'http', stations: 'status:503' }, { op: 'ensureStations', parallel: 3 }] },
  { name: 'Stations: cache file that is not JSON is ignored', steps: [
    { op: 'file', path: 'stations/stations.json', content: '{"fetchedAt":{now-0},"rows":[' }, { op: 'http', stations: 'file:stations_b.json' }, { op: 'ensureStations' }] },
  { name: 'Stations: cache file with a byte order mark is ignored', steps: [
    { op: 'file', path: 'stations/stations.json', content: `\ufeff{"fetchedAt":{now-0},"rows":${rowsA}}` }, { op: 'http', stations: 'status:500' }, { op: 'ensureStations' }] },
  { name: 'Stations: cache file "null" is no cache', steps: [
    { op: 'file', path: 'stations/stations.json', content: 'null' }, { op: 'http', stations: 'status:500' }, { op: 'ensureStations' }, { op: 'ensureStations' }] },
  { name: 'Stations: cache file with a number: every call fetches and fails', steps: [
    { op: 'file', path: 'stations/stations.json', content: '5' }, { op: 'http', stations: 'status:500' },
    { op: 'ensureStations', runtime: true }, { op: 'ensureStations', runtime: true },
    { op: 'http', stations: 'file:stations_a.json' }, { op: 'ensureStations' }] },
  { name: 'Stations: cache without rows: every call fails without fetching', steps: [
    { op: 'file', path: 'stations/stations.json', content: '{"fetchedAt":{now-1000}}' }, { op: 'http', stations: 'file:stations_a.json' },
    { op: 'ensureStations', runtime: true }, { op: 'ensureStations', runtime: true }] },
  { name: 'Stations: cache whose rows are null', steps: [
    { op: 'file', path: 'stations/stations.json', content: '{"fetchedAt":{now-1000},"rows":null}' }, { op: 'ensureStations', runtime: true }] },
  { name: 'Stations: cache whose rows are text', steps: [
    { op: 'file', path: 'stations/stations.json', content: '{"fetchedAt":{now-1000},"rows":"none"}' }, { op: 'ensureStations', runtime: true }] },
  { name: 'Stations: cache with a null row', steps: [
    { op: 'file', path: 'stations/stations.json', content: `{"fetchedAt":{now-1000},"rows":[null]}` }, { op: 'ensureStations', runtime: true }] },
  { name: 'Stations: fetchedAt as text is a number', steps: [
    { op: 'file', path: 'stations/stations.json', content: `{"fetchedAt":"{now-1000}","rows":${rowsA}}` }, { op: 'ensureStations' },
    { op: 'http', stations: 'file:stations_b.json' }, { op: 'advance', ms: 30 * DAY - 1001 }, { op: 'ensureStations' },
    { op: 'advance', ms: 1 }, { op: 'ensureStations' }] },
  { name: 'Stations: fetchedAt missing, null, in the future', steps: [
    { op: 'file', path: 'stations/stations.json', content: `{"rows":${rowsA}}` }, { op: 'http', stations: 'status:500' }, { op: 'ensureStations' },
    { op: 'file', path: 'stations/stations.json', content: `{"fetchedAt":null,"rows":${rowsA}}` }, { op: 'advance', ms: HOUR }, { op: 'ensureStations' },
    { op: 'file', path: 'stations/stations.json', content: `{"fetchedAt":{now--86400000},"rows":${rowsA}}` }, { op: 'advance', ms: HOUR }, { op: 'ensureStations' }, { op: 'ensureStations' }] },
  { name: 'Stations: rows that are not objects are skipped', steps: [
    { op: 'file', path: 'stations/stations.json', content: `{"fetchedAt":{now-1000},"rows":[1,"R16",true,[],{},{"gtfs_stop_id":""},{"gtfs_stop_id":"R16","complex_id":"611","stop_name":"Times Sq-42 St","borough":"M","daytime_routes":"N Q R W","ada":"1","gtfs_latitude":"40.754672","gtfs_longitude":"-73.986754"}]}` },
    { op: 'ensureStations' }] },
  { name: 'Stations: the cache cannot be written: the stale rows come back', nonRoot: true, steps: [
    stationsCache(rowsA, 31 * DAY), { op: 'chmod', path: 'stations/stations.json', mode: 0o444 }, { op: 'chmod', path: 'stations', mode: 0o555 },
    { op: 'http', stations: 'file:stations_b.json' }, { op: 'ensureStations', runtime: true }, { op: 'ensureStations' },
    { op: 'chmod', path: 'stations', mode: 0o755 }] },
  { name: 'Both: loaded together', steps: [
    { op: 'http', gtfs: 'file:gtfs_b.zip', stations: 'file:stations_b.json' }, { op: 'ensureData' }, { op: 'ensureStations' }] }
];

// ------------------------------------------------------------------ fakes
const RealDate = Date;
const state = { now: 0, gtfs: 'down', stations: 'down', fetches: [], logs: [] };
class FakeDate extends RealDate {
  constructor(...args) {
    if (args.length === 0) super(state.now); else super(...args);
  }
  static now() { return state.now; }
}
globalThis.Date = FakeDate;
const realLog = console.log;
console.log = (...args) => state.logs.push(['out', util.format(...args)]);
console.error = (...args) => state.logs.push(['err', util.format(...args)]);
const STATUS_TEXT = { 204: 'No Content', 404: 'Not Found', 429: 'Too Many Requests', 500: 'Internal Server Error', 502: 'Bad Gateway', 503: 'Service Unavailable' };
globalThis.fetch = async url => {
  url = String(url);
  state.fetches.push(url);
  const mode = url.startsWith('https://rrgtfsfeeds.s3.amazonaws.com/') ? state.gtfs : url.startsWith('https://data.ny.gov/') ? state.stations : 'unknown';
  await new Promise(resolve => setImmediate(resolve));
  if (mode.startsWith('file:')) return new Response(fs.readFileSync(path.join(scenarioDir, mode.slice(5))), { status: 200, statusText: 'OK' });
  if (mode.startsWith('status:')) {
    const status = Number(mode.slice(7));
    return new Response(status === 204 ? null : 'error', { status, statusText: STATUS_TEXT[status] });
  }
  if (mode === 'down') throw new TypeError('fetch failed');
  throw new Error(`unexpected fetch of ${url}`);
};

const work = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'stations-scenario-')));
const cacheDir = path.join(work, 'cache');
process.chdir(work);
const built = name => pathToFileURL(path.join(repo, 'dist/src', name)).href;
const sha256 = data => crypto.createHash('sha256').update(data).digest('hex');

function listFiles(dir, prefix = '') {
  if (!fs.existsSync(dir)) return [];
  return fs.readdirSync(dir, { withFileTypes: true }).sort((a, b) => (a.name < b.name ? -1 : 1)).flatMap(entry =>
    entry.isDirectory() ? [`${prefix}${entry.name}/`, ...listFiles(path.join(dir, entry.name), `${prefix}${entry.name}/`)] : [`${prefix}${entry.name}`]);
}

// What the Go test compares after every step
function observe(svc, info) {
  const files = {};
  for (const file of listFiles(cacheDir)) {
    if (file.endsWith('/')) { files[file] = 'dir'; continue; }
    const content = fs.readFileSync(path.join(cacheDir, file));
    files[file] = file.endsWith('.timestamp') ? content.toString() : `sha256:${sha256(content)}`;
  }
  return {
    stops: svc.getStopsData().length,
    transfers: svc.getTransfersData().length,
    routes: svc.getRoutesData().map(r => r.route_id).join(' '),
    names: ['R16', 'R16N', '635', 'Z99', 'H19N'].map(id => svc.getStopName(id)),
    known: ['R16', 'Z99', 'H19N'].map(id => svc.isKnownStop(id)),
    stations: ['R16', '635N', 'D43', 'Z99'].map(id => info.getStationInfo(id) ?? null),
    complex: info.getComplexStations('R16').map(s => s.stopId),
    files
  };
}

const expand = text => text.replace(/\{now-(-?\d+)\}/g, (_, n) => String(state.now - Number(n)));
// The part of a log line that does not depend on the runtime's wording of an error
const withoutErrorText = line => {
  const event = line.indexOf('"error":"');
  if (event >= 0) return line.slice(0, event + '"error":"'.length);
  const prefix = 'Failed to fetch MTA stations list: ';
  return line.startsWith(prefix) ? prefix : line;
};

const results = [];
let n = 0;
for (const scenario of scenarios) {
  fs.rmSync(cacheDir, { recursive: true, force: true });
  Object.assign(state, { now: RealDate.UTC(2026, 8, 24), gtfs: 'down', stations: 'down', fetches: [], logs: [] });
  n++;
  const svc = await import(`${built('services/stationService.js')}?scenario=${n}`);
  const info = await import(`${built('services/stationInfoService.js')}?scenario=${n}`);

  const steps = [];
  for (const step of scenario.steps) {
    let result;
    switch (step.op) {
      case 'file': {
        const file = path.join(cacheDir, step.path);
        fs.mkdirSync(path.dirname(file), { recursive: true });
        fs.writeFileSync(file, expand(step.content));
        break;
      }
      case 'copy': {
        const file = path.join(cacheDir, step.path);
        fs.mkdirSync(path.dirname(file), { recursive: true });
        fs.copyFileSync(path.join(scenarioDir, step.from), file);
        break;
      }
      case 'remove':
        fs.rmSync(path.join(cacheDir, step.path), { recursive: true, force: true });
        break;
      case 'chmod':
        fs.chmodSync(path.join(cacheDir, step.path), step.mode);
        break;
      case 'advance':
        state.now += step.ms;
        break;
      case 'http':
        if (step.gtfs) state.gtfs = step.gtfs;
        if (step.stations) state.stations = step.stations;
        break;
      case 'ensureData':
      case 'ensureStations': {
        const call = step.op === 'ensureData' ? svc.ensureDataLoaded : info.ensureStationInfoLoaded;
        const settled = await Promise.allSettled(Array.from({ length: step.parallel ?? 1 }, () => call()));
        result = settled.map(s => (s.status === 'fulfilled' ? 'ok' : step.runtime && step.op === 'ensureStations' ? 'error' : `error: ${s.reason.message}`));
        break;
      }
      default:
        throw new Error(`unknown op ${step.op}`);
    }
    const logs = state.logs.map(([stream, line]) => [stream, step.runtime ? withoutErrorText(line) : line]);
    steps.push({ ...step, ...(result && { result }), logs, fetches: state.fetches, state: observe(svc, info) });
    state.logs = [];
    state.fetches = [];
  }
  results.push({ name: scenario.name, ...(scenario.nonRoot && { nonRoot: true }), start: RealDate.UTC(2026, 8, 24), steps });
}
process.chdir(repo);
fs.rmSync(work, { recursive: true, force: true });

const out = path.join(testdata, 'golden/loader.json.gz');
fs.writeFileSync(out, zlib.gzipSync(JSON.stringify({ scenarios: results }) + '\n', { level: 9 }));
const stepCount = results.reduce((sum, s) => sum + s.steps.length, 0);
realLog(`wrote ${out}: ${results.length} scenarios, ${stepCount} steps (${(fs.statSync(out).size / 1024).toFixed(0)} KB)`);
for (const s of results) {
  const calls = s.steps.filter(step => step.result);
  realLog(`  ${s.name}: ${calls.map(step => step.result.join(',')).join(' | ')}`);
}
