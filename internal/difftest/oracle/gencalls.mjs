#!/usr/bin/env node
// Generate a large, deterministic script of tool calls from a corpus's own data.
//
//   node internal/difftest/oracle/gencalls.mjs <corpusName> <outScript> [--seed TEXT] [--profile main|express]
//
// The main profile covers every tool and argument (about 13,000 calls). The express profile is a
// few hundred calls around the 6, 7 and F and their express variants 6X, 7X and FX, for a corpus
// that has such trains (A-express).
//
// Every call step carries a "tag" (what it is meant to exercise) and, when the MCP input schema
// (the zod schemas in src/index.ts) would reject the arguments, "valid": false. Such calls never
// reach a handler through MCP, but the handlers can be called with them directly.
// The same corpus and seed always give the same script.
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { REPO, FEEDS, GTFS_FILES, loadCorpus, decodeFeed, readZipEntries, parseCSV, rng, writeJsonl } from './lib.mjs';

const argv = process.argv.slice(2);
const seedAt = argv.indexOf('--seed');
const seed = seedAt === -1 ? 'difftest' : argv.splice(seedAt, 2)[1];
const profileAt = argv.indexOf('--profile');
const profile = profileAt === -1 ? 'main' : argv.splice(profileAt, 2)[1];
const [corpusName, outScript] = argv;
if (!corpusName || !outScript || !['main', 'express'].includes(profile)) {
  console.error('usage: gencalls.mjs <corpusName> <outScript> [--seed TEXT] [--profile main|express]');
  process.exit(2);
}

const corpus = loadCorpus(corpusName);
const R = rng(`${seed}:${corpus.name}`);

// ---------------------------------------------------------------------------------------------
// The corpus's data

const gtfs = await readZipEntries(corpus.body('gtfs'), GTFS_FILES);
const stops = parseCSV(gtfs['stops.txt'].toString('utf8'));
const routes = parseCSV(gtfs['routes.txt'].toString('utf8'));
const stopName = new Map(stops.map(s => [s.stop_id, s.stop_name]));
const parents = stops.filter(s => s.location_type === '1');
const parentIds = parents.map(s => s.stop_id);
const isStop = id => stopName.has(id);
const parentOf = id => id.replace(/[NS]$/, '');

const stationRows = JSON.parse(corpus.body('stations').toString('utf8'));
const info = new Map(stationRows.map(r => [r.gtfs_stop_id, r]));
const complexMembers = new Map();
for (const row of stationRows) complexMembers.set(row.complex_id, [...(complexMembers.get(row.complex_id) ?? []), row.gtfs_stop_id]);
const linesAt = id => (info.get(id)?.daytime_routes ?? '').split(' ').filter(Boolean);
const complexLines = id => [...new Set((complexMembers.get(info.get(id)?.complex_id) ?? [id]).flatMap(linesAt))];
const allRiderLines = [...new Set(stationRows.flatMap(r => r.daytime_routes.split(' ').filter(Boolean)))].sort();
const routeIds = routes.map(r => r.route_id);

const names = [...new Set(parents.map(s => s.stop_name))];
const nameCount = new Map();
for (const s of parents) nameCount.set(s.stop_name, (nameCount.get(s.stop_name) ?? 0) + 1);
const sharedNames = names.filter(n => nameCount.get(n) > 1);

// Trips in the feeds: the station stops each still makes, in order
const trips = [];
for (const feed of Object.keys(FEEDS)) {
  const decoded = await decodeFeed(corpus.body(`feed:${feed}`));
  for (const entity of decoded.entity) {
    const update = entity.tripUpdate;
    if (!update?.trip?.routeId) continue;
    const calls = (update.stopTimeUpdate ?? []).filter(u => u.stopId && isStop(u.stopId)).map(u => u.stopId);
    if (calls.length >= 2) trips.push({ route: update.trip.routeId, calls });
  }
}
const riderName = route => (['GS', 'FS', 'H'].includes(route) ? 'S' : route === 'SI' ? 'SIR' : route.replace(/^([0-9A-Z])X$/, '$1'));
const terminalsAt = new Map(); // parent stop -> names of the terminals of trains calling there
for (const trip of trips) {
  const terminal = stopName.get(trip.calls[trip.calls.length - 1]);
  for (const stop of trip.calls.slice(0, -1)) {
    const key = parentOf(stop);
    terminalsAt.set(key, (terminalsAt.get(key) ?? new Set()).add(terminal));
  }
}

const alertFeed = JSON.parse(corpus.body('alerts').toString('utf8'));
const alertStopNames = [...new Set(alertFeed.entity.flatMap(e => (e.alert?.informed_entity ?? []).map(ie => ie.stop_id).filter(Boolean))
  .map(id => stopName.get(id)).filter(Boolean))];
const alertLines = [...new Set(alertFeed.entity.flatMap(e => (e.alert?.informed_entity ?? []).map(ie => ie.route_id).filter(Boolean)))].sort();
// What each alert is about, worked out the way src/services/alertService.ts does. Used only to
// choose arguments that find something; the expected answers always come from the server itself.
const SEVERITY = { 30: 'CRITICAL', 33: 'CRITICAL', 34: 'CRITICAL', 35: 'CRITICAL', 13: 'MAJOR', 26: 'MAJOR', 27: 'MAJOR', 28: 'MAJOR', 29: 'MAJOR',
  31: 'MAJOR', 32: 'MAJOR', 1: 'PLANNED', 14: 'PLANNED', 15: 'PLANNED', 16: 'PLANNED', 17: 'PLANNED', 18: 'PLANNED', 19: 'PLANNED', 20: 'PLANNED',
  21: 'PLANNED', 23: 'PLANNED' };
const CATEGORY = { 12: 'DELAYS', 13: 'DELAYS', 24: 'DELAYS', 26: 'DELAYS', 27: 'DELAYS', 28: 'DELAYS', 30: 'DELAYS', 33: 'SUSPENSIONS', 34: 'SUSPENSIONS',
  35: 'SUSPENSIONS', 22: 'REROUTES', 25: 'REROUTES', 29: 'REROUTES', 31: 'REROUTES', 32: 'REROUTES', 1: 'PLANNED_WORK', 14: 'PLANNED_WORK',
  15: 'PLANNED_WORK', 16: 'PLANNED_WORK', 17: 'PLANNED_WORK', 18: 'PLANNED_WORK', 19: 'PLANNED_WORK', 20: 'PLANNED_WORK', 21: 'PLANNED_WORK',
  23: 'PLANNED_WORK', 3: 'STATION_NOTICES', 10: 'STATION_NOTICES' };
const alertFacts = alertFeed.entity.filter(e => e.alert).map(e => {
  const informed = e.alert.informed_entity ?? [];
  const priority = Math.max(0, ...informed.map(ie => Number(String(ie['transit_realtime.mercury_entity_selector']?.sort_order ?? '').split(':').pop()) || 0));
  const periods = e.alert.active_period ?? [];
  const now = corpus.capturedAt / 1000;
  const english = t => (t?.translation ?? []).find(x => x.language === 'en')?.text ?? '';
  const text = `${english(e.alert.header_text)}\n${english(e.alert.description_text)}`;
  return {
    routes: [...new Set(informed.map(ie => ie.route_id).filter(Boolean))],
    stops: [...new Set(informed.map(ie => stopName.get(ie.stop_id)).filter(Boolean))],
    mentioned: names.filter(n => n.length > 4 && text.includes(n)),
    active: periods.length === 0 || periods.some(p => Number(p.start ?? 0) <= now && (!p.end || Number(p.end) > now)),
    severity: SEVERITY[priority] ?? 'MINOR',
    category: CATEGORY[priority] ?? 'OTHER'
  };
});
const activeAlerts = alertFacts.filter(a => a.active);
const activePlaces = [...new Set(activeAlerts.flatMap(a => [...a.stops, ...a.mentioned]))];
const outages = JSON.parse(corpus.body('outages').toString('utf8'));
const equipment = JSON.parse(corpus.body('equipment').toString('utf8'));
const outageStations = [...new Set(outages.map(o => o.station))];
const equipmentStations = [...new Set(equipment.map(e => e.station))];

// ---------------------------------------------------------------------------------------------
// Collecting calls

const calls = [];
const seen = new Set();
function call(tag, tool, args) {
  const key = `${tool}\u0000${JSON.stringify(args)}`;
  if (seen.has(key)) return;
  seen.add(key);
  calls.push({ op: 'call', tool, args, tag });
}

// ---------------------------------------------------------------------------------------------
// Station names the way riders type them

const ORDINAL_WORDS = ['', 'First', 'Second', 'Third', 'Fourth', 'Fifth', 'Sixth', 'Seventh', 'Eighth', 'Ninth', 'Tenth'];
const ordinal = n => {
  const tens = n % 100, ones = n % 10;
  return `${n}${tens >= 11 && tens <= 13 ? 'th' : ones === 1 ? 'st' : ones === 2 ? 'nd' : ones === 3 ? 'rd' : 'th'}`;
};
const EXPANSIONS = [
  [/\bSt\b/g, 'Street'], [/\bAv\b/g, 'Avenue'], [/\bAv\b/g, 'Ave'], [/\bSq\b/g, 'Square'], [/\bPkwy\b/g, 'Parkway'],
  [/\bBlvd\b/g, 'Boulevard'], [/\bHts\b/g, 'Heights'], [/\bCtr\b/g, 'Center'], [/\bPk\b/g, 'Park'], [/\bWash\b/g, 'Washington'],
  [/^W\b/, 'West'], [/^E\b/, 'East']
];
/** Spellings of a station name that the server's normalisation is meant to fold together. */
function variants(name) {
  const out = new Set();
  out.add(name.replace(/\b(\d+) (St|Av|Sts|Rd|Dr)\b/g, (_, n, word) => `${ordinal(Number(n))} ${word}`));
  out.add(name.replace(/\b(\d+) (St|Av)\b/g, (_, n, word) => `${ordinal(Number(n))} ${word === 'St' ? 'Street' : 'Avenue'}`));
  out.add(name.replace(/\b(\d+) (St|Av)\b/g, (_, n, word) => (Number(n) <= 10 ? `${ORDINAL_WORDS[Number(n)]} ${word}` : `${n} ${word}`)));
  for (const [pattern, replacement] of EXPANSIONS) out.add(name.replace(pattern, replacement));
  out.add(name.replace(/[-/]/g, ' '));
  out.add(name.replace(/-/g, ' - '));
  out.add(name.replace(/\bSt\b/g, 'St.').replace(/\bAv\b/g, 'Av.'));
  out.add(name.replace(/'/g, ''));
  out.add(name.replace(/'/g, '’'));
  out.add(name.replace(/[()]/g, ''));
  out.add(name.toLowerCase().replace(/\bst\b/g, 'street').replace(/\bav\b/g, 'avenue').replace(/-/g, ' '));
  out.delete(name);
  return [...out];
}
const beforeDash = name => name.split(/[-/]/)[0].trim();
const afterDash = name => name.split(/[-/]/).slice(1).join(' ').trim();
const firstWord = name => name.split(/[\s\-/]+/)[0];
/** Slips of the keyboard. The server has no fuzzy matching: some of these still match, most do not. */
function typo(name) {
  const letters = [...name];
  const at = 1 + R.int(Math.max(1, letters.length - 2));
  const kind = R.int(8);
  if (kind === 0) letters.splice(at, 1);
  else if (kind === 1 && at + 1 < letters.length) [letters[at], letters[at + 1]] = [letters[at + 1], letters[at]];
  else if (kind === 2) letters.splice(at, 0, letters[at]);
  else if (kind === 3) letters[at] = 'x';
  else if (kind === 4) return name.slice(0, -1);
  else if (kind === 5) return name.replace(' ', '  ');
  else if (kind === 6) return `${name}.`;
  else return name.replace(/[-/]/, R.pick([' ', ' - ', ', ', '']));
  return letters.join('');
}

const pickLineOwn = id => R.pick(complexLines(id).length > 0 ? complexLines(id) : allRiderLines);
const pickLineOther = id => R.pick(allRiderLines.filter(l => !complexLines(id).includes(l)));
const lineSpelling = line => R.pick([line, line, line.toLowerCase(), ` ${line} `, line === 'S' ? R.pick(['GS', 'FS', 'H']) : line === 'SIR' ? 'SI' : `${line}X`]);

// ---------------------------------------------------------------------------------------------
// The express profile: the 6, 7 and F with their express variants

function expressCalls() {
  const NT = 'next_trains';
  const EXPRESS = { 6: '6X', 7: '7X', F: 'FX' };
  const lines = Object.keys(EXPRESS);
  const express = Object.values(EXPRESS);
  const missing = express.filter(x => !trips.some(t => t.route === x));
  if (missing.length > 0) throw new Error(`corpus ${corpus.name} has no ${missing.join(', ')} trips: the express profile needs a corpus such as A-express`);
  const onLine = line => parents.filter(s => linesAt(s.stop_id).includes(line));

  call('warmup', 'find_station', { query: 'Times Sq-42 St' });
  call('warmup', NT, { stop_id: '127' });

  for (const line of lines) {
    const x = EXPRESS[line];
    const stations = onLine(line);
    // Every station of the line, unfiltered: locals and expresses side by side
    for (const s of stations) call('ex.stop_id', NT, { stop_id: s.stop_id, limit: 10 });
    for (const s of R.sample(stations, 4)) {
      call('ex.platform', NT, { stop_id: `${s.stop_id}N` });
      call('ex.platform', NT, { stop_id: `${s.stop_id}S`, line: x });
    }
    for (const s of R.sample(stations, 5)) {
      call('ex.name', NT, { station: s.stop_name });
      call('ex.name', NT, { station: s.stop_name.toLowerCase(), line });
      call('ex.name', NT, { station: R.pick([s.stop_name, ...variants(s.stop_name)]), line: x });
    }
    // The line, its express, and how riders may type them
    for (const s of R.sample(stations, 6)) {
      for (const spelled of [line, x, line.toLowerCase(), x.toLowerCase(), ` ${x} `]) {
        call('ex.line', NT, { stop_id: s.stop_id, line: spelled, limit: R.pick([3, 5, 10]) });
      }
    }
    for (const s of R.sample(stations.filter(st => terminalsAt.has(st.stop_id)), 2)) {
      const row = info.get(s.stop_id);
      const own = [row?.north_direction_label, row?.south_direction_label, ...(terminalsAt.get(s.stop_id) ?? [])].filter(Boolean);
      for (const direction of ['uptown', 'downtown', 'manhattan', 'queens', 'brooklyn', 'bronx', 'N', 'S', 'northbound', 'sideways', ...own]) {
        call('ex.direction', NT, { stop_id: s.stop_id, direction, limit: 10 });
        call('ex.direction', NT, { stop_id: s.stop_id, direction, line: R.pick([line, x, x.toLowerCase()]) });
      }
    }
    // One-seat rides along the line, on its local and its express trains
    const lineTrips = trips.filter(t => t.route === line || t.route === x);
    for (let n = 0; n < 24; n++) {
      const trip = R.pick(lineTrips);
      const i = R.int(trip.calls.length - 1);
      const j = i + 1 + R.int(trip.calls.length - 1 - i);
      const from = parentOf(trip.calls[i]), to = parentOf(trip.calls[j]);
      if (n % 4 === 0) call('ex.to', NT, { stop_id: from, to_stop_id: to, limit: 10 });
      else if (n % 4 === 1) call('ex.to', NT, { stop_id: from, to_stop_id: to, line: x, limit: 10 });
      else if (n % 4 === 2) call('ex.to', NT, { stop_id: from, to: stopName.get(to), line: R.pick([line, line.toLowerCase(), x.toLowerCase()]) });
      else call('ex.to', NT, { station: stopName.get(from), line, to: stopName.get(to).toLowerCase(), limit: 10 });
    }
    // An express the station does not have
    for (const s of R.sample(stations, 2)) call('ex.line.other', NT, { stop_id: s.stop_id, line: EXPRESS[R.pick(lines.filter(l => l !== line))] });
  }
  // Complexes where these lines meet others
  for (const id of ['631', '635', '725', '127', 'D17', 'A32', '719', 'G14', 'F15', '621', '718', 'D43'].filter(isStop)) {
    call('ex.hub', NT, { stop_id: id, limit: 10 });
    for (const x of express) call('ex.hub', NT, { stop_id: id, line: x });
  }

  for (const line of [...lines, ...express]) {
    for (const spelled of [line, line.toLowerCase(), ` ${line} `]) {
      call('ex.status', 'service_status', { line: spelled });
      call('ex.disruptions', 'service_disruptions', { line: spelled });
    }
    for (const severity of ['ALL', 'MAJOR', 'PLANNED']) call('ex.disruptions', 'service_disruptions', { line, severity });
    for (const active_only of [undefined, true, false]) call('ex.alerts', 'subway_alerts', active_only === undefined ? { line } : { line, active_only });
    call('ex.alerts', 'subway_alerts', { line: line.toLowerCase(), active_only: false, category: 'PLANNED_WORK' });
  }
  call('ex.status', 'service_status', {});
  call('ex.disruptions', 'service_disruptions', {});
  call('ex.alerts', 'subway_alerts', { active_only: false });

  for (const line of lines) {
    const x = EXPRESS[line];
    for (const s of R.sample(onLine(line), 4)) {
      call('ex.transfers', 'station_transfers', { stop_id: s.stop_id });
      call('ex.transfers', 'station_transfers', { station: s.stop_name, line: R.pick([line, x, x.toLowerCase()]) });
      call('ex.find', 'find_station', { query: s.stop_name });
      call('ex.find', 'find_station', { query: beforeDash(s.stop_name).toLowerCase() });
      call('ex.nearest', 'nearest_station', { lat: Number(s.stop_lat), lon: Number(s.stop_lon), service_filter: [R.pick([x, x.toLowerCase(), line])], limit: 3 });
    }
  }
}

if (profile === 'express') {
  try {
    expressCalls();
  } catch (error) {
    console.error(`gencalls: ${error.message}`);
    process.exit(1);
  }
  await finish(); // exits
}

// ---------------------------------------------------------------------------------------------
// next_trains

const NT = 'next_trains';
// Warm-up, as a running server has it: static data loaded before anything else is asked
call('warmup', 'find_station', { query: 'Times Sq-42 St' });
call('warmup', NT, { stop_id: '127' });

for (const id of parentIds) call('nt.stop_id', NT, { stop_id: id });

for (const id of R.sample(parentIds, 250)) {
  call('nt.platform', NT, { stop_id: `${id}N` });
  call('nt.platform', NT, { stop_id: `${id}S` });
}
for (const id of R.sample(parentIds, 20)) {
  call('nt.platform', NT, { stop_id: `${id.toLowerCase()}n` });
  call('nt.platform', NT, { stop_id: ` ${id}S ` });
  call('nt.stop_id', NT, { stop_id: ` ${id.toLowerCase()}\t` });
}
for (const id of ['999', 'ZZZ', 'N', 'S', 'NS', '1', '127X', '127NN', 'H19', 'H19N', '-1', '0', '127 N', 'R16N S']) call('nt.stop_id.unknown', NT, { stop_id: id });

for (const name of names) call('nt.name.full', NT, { station: name });
for (const name of R.sample(names, 220)) call('nt.name.lower', NT, { station: name.toLowerCase() });
for (const name of R.sample(names, 25)) call('nt.name.upper', NT, { station: `  ${name.toUpperCase()} ` });
for (const name of R.sample([...new Set(names.map(beforeDash))], 150)) call('nt.name.part', NT, { station: name });
for (const name of R.sample([...new Set(names.map(afterDash).filter(Boolean))], 110)) call('nt.name.part', NT, { station: name.toLowerCase() });
for (const name of R.sample([...new Set(names.map(firstWord))], 110)) call('nt.name.part', NT, { station: name.toLowerCase() });
for (const name of names) {
  const options = variants(name);
  if (options.length > 0) call('nt.name.variant', NT, { station: R.pick(options) });
}
const AMBIGUOUS = ['23 st', '86 st', '14th st', '14 st', '125 st', '96 st', '103 st', '116 st', '145 st', 'canal st', 'chambers st', 'fulton st',
  '7 av', '34 st', '42 st', '42nd street', '59 st', '57 st', '50 st', '28 st', '72 st', '77 st', '18 av', 'kings hwy', 'church av', 'bay pkwy',
  'broadway', 'gun hill rd', 'pelham pkwy', '111 st', 'union sq', 'times square', 'grand central', 'penn station', 'wall st', 'spring st',
  'prospect av', '36 st', '5 av', 'avenue u', 'jay st', 'atlantic av', 'court sq', 'world trade center', 'wtc', 'jfk', 'yankee stadium',
  'coney island', 'rockaway', 'jamaica', 'flushing', 'st george', 'broad channel', 'citi field', 'grand central terminal', 'atlantic terminal'];
for (const name of [...AMBIGUOUS, ...sharedNames]) call('nt.name.ambiguous', NT, { station: name });
for (const name of ['atlantis', 'zzzz', 'nowhere st', '!!!', '0', '12345', 'a', 'st', 'av', 'the', '\u00e9cole', '42', 'forty second street']) {
  call('nt.name.unknown', NT, { station: name });
}

// line: the station's own lines, lines it does not have, and how riders spell lines
for (const id of R.sample(parentIds, 280)) call('nt.line.own', NT, { stop_id: id, line: pickLineOwn(id) });
for (const id of R.sample(parentIds, 120)) call('nt.line.other', NT, { stop_id: id, line: pickLineOther(id) });
for (const id of R.sample(parentIds, 90)) call('nt.line.spelling', NT, { stop_id: id, line: lineSpelling(pickLineOwn(id)) });
for (const s of R.sample(parents, 150)) call('nt.line.name', NT, { station: s.stop_name, line: pickLineOwn(s.stop_id) });
for (const name of [...sharedNames, ...AMBIGUOUS.slice(0, 30)]) {
  const candidates = parents.filter(s => s.stop_name.toLowerCase() === name.toLowerCase());
  const own = candidates.length > 0 ? R.pick(candidates).stop_id : R.pick(parentIds);
  call('nt.line.disambiguate', NT, { station: name, line: pickLineOwn(own) });
  call('nt.line.disambiguate', NT, { station: name, line: R.pick(allRiderLines) });
}
for (const line of [...routeIds, 'S', 'SIR', 'SI', 'ZZ', '', ' ', 'x', '10', 'a', 'gs']) {
  call('nt.line.every', NT, { stop_id: R.pick(['127', '631', '635', 'A27', 'R16', 'D17', '235', 'S31', 'H04', '902']), line });
}

// direction
const DIRECTIONS = ['uptown', 'downtown', 'manhattan', 'brooklyn', 'queens', 'bronx', 'N', 'S', 'north', 'southbound', 'Manhattan-bound',
  'to the Bronx', 'sideways'];
const MORE_DIRECTIONS = ['n', 's', 'South', 'NORTHBOUND', 'north bound', 'south-bound', 'Uptown', 'DOWNTOWN', 'the bronx', 'towards Queens',
  'toward Brooklyn', 'Brooklyn-bound', 'queens bound', 'inbound', 'outbound', 'last stop', 'staten island', 'coney island', '', '  ', 'bound',
  'to', 'to the', '-bound', 'east', 'west', 'Uptown & The Bronx', 'Downtown & Brooklyn', 'the', 'up', 'man', 'b', 'st', 'av', '8 av', 'to manhattan bound',
  'TO THE the bronx', 'uptown and the bronx', 'jamaica', 'far rockaway', 'flushing', '242 st', 'new lots'];
const directionStations = R.sample(parentIds.filter(id => terminalsAt.has(id)), 46);
for (const id of directionStations) {
  for (const direction of DIRECTIONS) call('nt.direction', NT, { stop_id: id, direction });
  const row = info.get(id);
  const own = [row?.north_direction_label, row?.south_direction_label, ...(terminalsAt.get(id) ?? [])].filter(Boolean);
  for (const direction of own) {
    call('nt.direction.own', NT, { stop_id: id, direction });
    call('nt.direction.own', NT, { stop_id: id, direction: R.pick([direction.toLowerCase(), `${firstWord(direction).toLowerCase()}`, `to ${direction}`, `${direction}-bound`]) });
  }
}
for (const id of R.sample(parentIds, 9)) for (const direction of MORE_DIRECTIONS) call('nt.direction.more', NT, { stop_id: id, direction });
// Terminals: both platforms carry the departing direction's label
const terminalIds = parentIds.filter(id => [info.get(id)?.north_direction_label, info.get(id)?.south_direction_label].includes('Last Stop'));
for (const id of terminalIds) {
  call('nt.direction.terminal', NT, { stop_id: id, direction: R.pick(['N', 'S', 'north', 'south']) });
  call('nt.direction.terminal', NT, { stop_id: id, direction: 'last stop' });
  call('nt.direction.terminal', NT, { stop_id: id, direction: R.pick(['manhattan', 'brooklyn', 'queens', 'bronx', 'uptown', 'downtown']) });
}

// limit
const LIMITS = [0, 1, 3, 10, 50, -1, 2.5, 5, 9.99, 11, 0.5, -0.5, 1e9, -1e9, 1e-7, 7.000001];
for (const id of R.sample(parentIds.filter(id => terminalsAt.has(id)), 14)) for (const limit of LIMITS) call('nt.limit', NT, { stop_id: id, limit });

// to / to_stop_id: one-seat rides
function tripPair() {
  const trip = R.pick(trips);
  const i = R.int(trip.calls.length - 1);
  const j = i + 1 + R.int(trip.calls.length - 1 - i);
  return { trip, from: trip.calls[i], to: trip.calls[j] };
}
for (let n = 0; n < 700; n++) {
  const { from, to } = tripPair();
  call('nt.to.ids', NT, { stop_id: parentOf(from), to_stop_id: parentOf(to) });
}
for (let n = 0; n < 420; n++) {
  const { trip, from, to } = tripPair();
  const fromName = stopName.get(from), toName = stopName.get(to);
  const args = { station: fromName, to: R.chance(0.5) ? toName : R.pick([toName.toLowerCase(), ...variants(toName)]) };
  if (R.chance(0.5)) args.line = riderName(trip.route);
  call('nt.to.names', NT, args);
}
for (let n = 0; n < 280; n++) {
  const { from, to } = tripPair();
  call('nt.to.platform', NT, { stop_id: from, to: stopName.get(to).toLowerCase() });
}
for (let n = 0; n < 130; n++) {
  const { from, to } = tripPair();
  call('nt.to.platform', NT, { stop_id: parentOf(from), to_stop_id: R.pick([to, to.toLowerCase(), ` ${to} `]) });
}
for (let n = 0; n < 240; n++) {
  const { trip, from, to } = tripPair();
  const args = { stop_id: parentOf(from), to_stop_id: parentOf(to) };
  if (R.chance(0.6)) args.limit = R.pick([1, 2, 3, 10, 10, 10]);
  if (R.chance(0.4)) args.line = R.chance(0.8) ? riderName(trip.route) : R.pick(allRiderLines);
  if (R.chance(0.4)) args.direction = R.pick([...DIRECTIONS, from.slice(-1)]);
  call('nt.to.combo', NT, args);
}
for (let n = 0; n < 200; n++) {
  const { from, to } = tripPair();
  call('nt.to.reverse', NT, { stop_id: parentOf(to), to_stop_id: parentOf(from) });
}
for (let n = 0; n < 150; n++) {
  const from = R.pick(parentIds), to = R.pick(parentIds);
  call('nt.to.random', NT, R.chance(0.5) ? { stop_id: from, to_stop_id: to } : { stop_id: from, to: stopName.get(to) });
}
// Trunk lines with local and express service: the first to leave is not always the first to arrive
const busy = parentIds.filter(id => complexLines(id).length >= 3);
for (let n = 0; n < 2000 && calls.filter(c => c.tag === 'nt.to.trunk').length < 160; n++) {
  const { from, to } = tripPair();
  if (busy.includes(parentOf(from)) && busy.includes(parentOf(to))) call('nt.to.trunk', NT, { stop_id: parentOf(from), to_stop_id: parentOf(to), limit: 10 });
}
for (const [from, to] of [['120', '127'], ['127', '120'], ['A15', 'A24'], ['A24', 'A15'], ['631', '635'], ['635', '631'], ['635', '640'], ['621', '631'],
  ['A27', 'A32'], ['A32', 'A27'], ['D17', 'D21'], ['R16', 'R20'], ['R20', 'R16'], ['123', '132'], ['132', '123'], ['A41', 'A34'], ['235', '418'],
  ['G14', 'G08'], ['710', '718'], ['718', '710'], ['D15', 'D20'], ['A09', 'A24'], ['R31', 'R36'], ['239', '234']]) {
  if (!isStop(from) || !isStop(to)) continue;
  call('nt.to.trunk', NT, { stop_id: from, to_stop_id: to, limit: 10 });
  call('nt.to.trunk', NT, { stop_id: from, to: stopName.get(to), limit: 10 });
}
// The destination is in the boarding complex, or is the boarding station itself
for (const members of R.sample([...complexMembers.values()].filter(m => m.length > 1), 22)) {
  const [a, b] = R.sample(members, 2);
  call('nt.to.same_complex', NT, { stop_id: a, to_stop_id: b });
  call('nt.to.same_complex', NT, { stop_id: a, to: stopName.get(b) });
}
for (const id of R.sample(parentIds, 12)) {
  call('nt.to.same_station', NT, { stop_id: id, to_stop_id: id });
  call('nt.to.same_station', NT, { station: stopName.get(id), to: stopName.get(id) });
}
// A destination name that fits several stations is not a question: the trains decide
const HUBS = ['127', 'R16', 'A27', '725', '635', 'R20', 'L03', '631', 'D17', 'R17', 'A24', '125', '235', 'D24', 'R31', 'A38', '229', '418', 'A41',
  'R29', 'A32', 'D20', '132', 'L02', 'D19', '120', 'A15', '621', 'G22', '719', '710', 'A51', 'L22', 'M11', 'F15'].filter(isStop);
const TO_AMBIGUOUS = ['23 st', '86 st', '14 st', '125 st', '96 st', 'canal st', 'chambers st', 'fulton st', '7 av', '34 st', '42 st', '59 st',
  '50 st', '28 st', '72 st', '103 st', '116 st', '145 st', 'broadway', 'church av', 'kings hwy', 'union sq', 'jay st', 'court sq', 'wall st'];
for (const hub of HUBS) for (const name of R.sample(TO_AMBIGUOUS, 6)) call('nt.to.ambiguous', NT, { stop_id: hub, to: name, limit: 10 });
for (const name of sharedNames) {
  const id = R.pick(parents.filter(s => s.stop_name === name)).stop_id;
  const earlier = trips.flatMap(t => { const at = t.calls.findIndex(c => parentOf(c) === id); return at > 0 ? [t.calls[R.int(at)]] : []; });
  if (earlier.length > 0) call('nt.to.ambiguous', NT, { stop_id: parentOf(R.pick(earlier)), to: name.toLowerCase(), limit: 10 });
}
for (const to of ['atlantis', 'zzzz', 'nowhere st', '', '   ', '!!!', 'st', 'a'.repeat(100), 'x'.repeat(101), `${'times sq '.repeat(12)}`]) {
  call('nt.to.unknown', NT, { stop_id: R.pick(HUBS), to });
}
for (const to of ['999', 'ZZZ', 'N', '', ' ', '1234567890', '12345678901', '127NS']) call('nt.to.unknown', NT, { stop_id: R.pick(HUBS), to_stop_id: to });
for (const hub of R.sample(HUBS, 8)) {
  call('nt.both', NT, { station: R.pick(['union sq', 'no such place', '23 st', '']), stop_id: hub });  // stop_id wins
  call('nt.to.both', NT, { stop_id: hub, to: 'coney island', to_stop_id: '631' });       // to_stop_id wins
  call('nt.to.both', NT, { station: 'no such place', stop_id: hub, to_stop_id: 'D43' }); // stop_id wins
  call('nt.to.both', NT, { stop_id: hub, to: 'atlantis', to_stop_id: '' });
}

// Everything at once
for (let n = 0; n < 520; n++) {
  const { trip, from, to } = tripPair();
  const base = R.chance(0.7) ? parentOf(from) : R.pick(parentIds);
  const args = {};
  const how = R.int(4);
  if (how === 0) args.stop_id = base;
  else if (how === 1) args.stop_id = R.chance(0.7) ? from : `${base}${R.pick(['N', 'S'])}`;
  else if (how === 2) args.station = stopName.get(base);
  else args.station = R.pick([stopName.get(base).toLowerCase(), ...variants(stopName.get(base))]);
  if (R.chance(0.5)) args.line = R.chance(0.7) ? riderName(trip.route) : R.chance(0.5) ? pickLineOwn(base) : lineSpelling(R.pick(allRiderLines));
  if (R.chance(0.5)) args.direction = R.pick([...DIRECTIONS, ...MORE_DIRECTIONS, ...(terminalsAt.get(base) ?? [])]);
  if (R.chance(0.4)) args.limit = R.pick(LIMITS);
  if (R.chance(0.45)) {
    if (R.chance(0.5)) args.to_stop_id = R.chance(0.75) ? parentOf(to) : R.pick(parentIds);
    else args.to = R.chance(0.75) ? stopName.get(to) : R.pick([...TO_AMBIGUOUS, ...names]);
  }
  call('nt.combo', NT, args);
}

// ---------------------------------------------------------------------------------------------
// find_station

const FS = 'find_station';
for (const name of names) call('fs.name.full', FS, { query: name });
for (const name of R.sample(names, 110)) call('fs.name.lower', FS, { query: name.toLowerCase() });
for (const name of R.sample(names, 30)) call('fs.name.upper', FS, { query: ` ${name.toUpperCase()}  ` });
for (const name of new Set(names.map(beforeDash))) call('fs.partial', FS, { query: name.toLowerCase() });
for (const name of R.sample([...new Set(names.map(afterDash).filter(Boolean))], 130)) call('fs.partial', FS, { query: name });
for (const name of R.sample([...new Set(names.map(firstWord))], 150)) call('fs.partial', FS, { query: name });
for (const name of R.sample(names, 90)) {
  const lower = name.toLowerCase();
  call('fs.partial', FS, { query: lower.slice(0, 3 + R.int(Math.max(1, lower.length - 3))) });
  call('fs.partial', FS, { query: lower.slice(R.int(Math.max(1, lower.length - 4))) });
}
for (const name of names) {
  const options = variants(name);
  if (options.length > 0 && R.chance(0.6)) call('fs.variant', FS, { query: R.pick(options) });
}
for (const name of R.sample(names, 90)) call('fs.typo', FS, { query: typo(name) });
for (const q of ['1', '4', '7', '8', '14', '23', '34', '42', '59', '86', '96', '103', '116', '125', '145', '168', '181', '207', '242', '9 av', '4 av',
  '42 st', '242 st', '242', '2 av', '25 av', '25 st', '5 av', '1 av', '110', '110 st', '14th', '23rd', '42nd', '1st av', '2nd av', '3rd av', '138']) {
  call('fs.number', FS, { query: q });
}
for (const q of ['jfk', 'wtc', 'WTC', ' wtc ', 'yan', 'bay', 'ave', 'st', 'av', 'sq', 'pk', 'sts', 'a', 'x', 'zz', 'the', 'and', 'of', 'grand central terminal',
  'Grand Central Terminal', 'citi field', 'atlantic terminal', 'world trade center', 'penn', 'penn station', 'port authority', 'herald', 'herald square',
  'union square', 'times square', 'columbus circle', 'barclays', 'barclays center', 'yankee stadium', 'coney', 'coney island', 'airport', 'howard beach',
  'first avenue', 'second ave', 'third av', 'fifth avenue', 'Fifth Av', 'seventh avenue', 'eighth av', 'tenth', 'fifth', 'st george', 'st. george',
  'saint george', "prince's bay", 'prince’s bay', 'princes bay', 'w 4', 'west 4th', 'west 4th street', 'w 4 st', 'e 180', 'east 180 st', 'e 105',
  'washington sq', 'wash sq', 'jackson heights', 'jackson hts', 'crown heights', 'brooklyn college', 'medgar evers', 'hudson yards', 'bryant park',
  'lex', 'lexington', 'lexington av', 'lexington avenue', 'lexington av/59 st', 'lexington av/53 st', '59 st lexington', 'broadway junction', 'broadway jct',
  '182nd st', '183 st', '182-183 sts', '47-50 sts', '50th st', '47 st', 'rockefeller', 'rockefeller ctr', 'museum', 'museum of natural history', '81 st',
  'college', 'stadium', 'park', 'beach', 'island', 'junction', 'blvd', 'boulevard', 'parkway', 'pkwy', 'center', 'ctr', 'heights', 'hts', 'east', 'west', 'w', 'e']) {
  call('fs.alias', FS, { query: q });
}
for (const q of ['', '   ', '\t', '\n', ' \u00a0 ', '\u3000', '\u200b', '-', '/', '.', "'", '’', '()', '(', '!!!', '???', '*', '.*', '[a-z]+', '\\', '"', '<b>times</b>', 'times sq; drop', '%', '_', '&',
  'caf\u00e9', '\u00c9cole', 'Stra\u00dfe', '\u0130stanbul', '\u041f\u0440\u0438\u0432\u0435\u0442', '\u99c5', '\u6642\u4ee3\u5e83\u5834', '\ud83d\ude87', '\ud83d\ude87 times sq', '\uff34\uff49\uff4d\uff45\uff53 \uff33\uff51',
  'times\u00a0sq', 'times\u2028sq', 'Times  Sq', 'times-sq', 'times sq 42 st', 'times sq - 42 st', '42 st times sq', 'TIMES SQ-42 ST', 'toString', '__proto__', 'constructor',
  'hasOwnProperty', 'null', 'undefined', 'NaN', 'true', '0', '-1', '1e3', 'x'.repeat(300), 'st '.repeat(60), '\u0000', 'a\u0000b', '\u0301', 'e\u0301cole']) {
  call('fs.odd', FS, { query: q });
}
// Where JavaScript and Go disagree unless the port is careful: what trim() strips (U+FEFF yes,
// U+0085 and U+180E no) and full Unicode case mapping. (A lone surrogate is left out on purpose:
// a Go string cannot hold one, so that answer could never be byte-identical.)
for (const q of ['\ufefftimes sq', 'times sq\ufeff', '\u0085times sq', 'times sq\u0085', '\u2028times sq\u2029', '\u180etimes sq', '\u1680times sq\u2003',
  '\u00a0times sq\u202f', '\u205ftimes sq\u3000', '\u200btimes sq', '\ufeff', '\u0085', 'TIMES SQ\u0130', '\u0130stanbul St', '\u039f\u0394\u039f\u03a3',
  'STRASSE', 'stra\u00dfe', '\ufb01rst av', 'DZ\u01c5\u01c6', '\u212aings Hwy', 'K\u0131ngs Hwy', '\u017ft george']) {
  call('fs.unicode', FS, { query: q });
  call('nt.unicode', NT, { station: q });
}
for (const line of ['\u00df', '\ufb01', '\u0149', '\u01c6', '\u0131', '\u017f', '\u00b5', '\u00e9', '\u00ff', 'i\u0307', '\u01f0', '\ufeffL', 'L\u0085', '\u2028l\u2029', '\u212a']) {
  call('ss.unicode', 'service_status', { line });
  call('nt.unicode', NT, { stop_id: '127', line });
  call('sd.unicode', 'service_disruptions', { line });
  call('sa.unicode', 'subway_alerts', { line });
}
for (const direction of ['\ufeffuptown', 'uptown\u0085', '\u2028uptown', 'UPTOWN\u0130', 'Manhattan\u2011bound', 'to\u00a0the\u00a0Bronx']) {
  call('nt.unicode', NT, { stop_id: '127', direction });
}

// ---------------------------------------------------------------------------------------------
// station_transfers

const ST = 'station_transfers';
for (const id of parentIds) call('st.stop_id', ST, { stop_id: id });
for (const id of R.sample(parentIds, 40)) call('st.stop_id', ST, { stop_id: R.pick([`${id}N`, `${id}S`, id.toLowerCase(), ` ${id} `, `${id.toLowerCase()}s`]) });
for (const id of ['999', 'ZZZ', 'N', 'S', '', ' ', '127X', 'H19', 'H19N']) call('st.unknown', ST, { stop_id: id });
for (const name of R.sample(names, 150)) call('st.name', ST, { station: R.pick([name, name, name.toLowerCase(), ...variants(name)]) });
for (const s of R.sample(parents, 110)) call('st.line.own', ST, { station: s.stop_name, line: pickLineOwn(s.stop_id) });
for (const s of R.sample(parents, 50)) call('st.line.other', ST, { station: s.stop_name, line: pickLineOther(s.stop_id) });
for (const id of R.sample(parentIds, 40)) call('st.line.stop_id', ST, { stop_id: id, line: R.pick(allRiderLines) });
for (const name of [...AMBIGUOUS, ...sharedNames.slice(0, 40)]) {
  call('st.ambiguous', ST, { station: name });
  call('st.ambiguous', ST, { station: name, line: lineSpelling(R.pick(allRiderLines)) });
}
for (const name of ['atlantis', 'zzzz', '', '  ', '!!!', 'st', '42', 'x'.repeat(200)]) call('st.unknown', ST, { station: name });
for (const id of R.sample(parentIds, 10)) call('st.both', ST, { station: 'no such place', stop_id: id });

// ---------------------------------------------------------------------------------------------
// nearest_station

const NS = 'nearest_station';
const coords = s => ({ lat: Number(s.stop_lat), lon: Number(s.stop_lon) });
for (const s of R.sample(parents, 110)) call('ns.station', NS, coords(s));
for (const s of R.sample(parents, 40)) call('ns.station', NS, { ...coords(s), limit: R.pick([1, 2, 3, 10, 20]), radius: R.pick([100, 250, 500, 2000]) });
const round6 = x => Math.round(x * 1e6) / 1e6;
const around = () => ({ lat: round6(40.55 + R.next() * 0.37), lon: round6(-74.05 + R.next() * 0.33) });
/** A point up to `meters` north/south and east/west of a station. */
const near = (s, meters) => {
  const { lat, lon } = coords(s);
  return { lat: round6(lat + (R.next() * 2 - 1) * meters / 111320), lon: round6(lon + (R.next() * 2 - 1) * meters / (111320 * Math.cos(lat * Math.PI / 180))) };
};
for (const s of R.sample(parents, 70)) call('ns.near', NS, near(s, R.pick([80, 300, 700, 1500])));
for (let n = 0; n < 40; n++) call('ns.city', NS, around());
for (const [lat, lon] of [[51.5074, -0.1278], [0, 0], [90, 0], [-90, 0], [40.7, 179.9], [40.7, -180], [40.7, 180], [-40.7, 74], [40.7, 74], [41.3, -73.9], [40.2, -74.0],
  [40.75, -73.0], [40.75, -75.0], [91, 0], [-91, 0], [40.7, 181], [40.7, -181], [1e9, 1e9], [40.5, -74.25], [40.643, -74.074], [40.5127, -74.2519]]) {
  call('ns.far', NS, { lat, lon });
  call('ns.far', NS, { lat, lon, radius: 5000, limit: 3 });
}
const spots = R.sample(parents, 14).map(coords);
for (const spot of spots) {
  for (const limit of [0, 1, 20, 100, 2.5, -3, 21, 19.9]) call('ns.limit', NS, { ...spot, limit });
  for (const radius of [0, -5, 50, 500, 5000, 1e6, 0.5, 1, 999.5, 1000, 1001]) call('ns.radius', NS, { ...spot, radius });
  call('ns.accessible', NS, { ...spot, accessible_only: true });
  call('ns.accessible', NS, { ...spot, accessible_only: false });
  call('ns.accessible', NS, { ...spot, accessible_only: true, radius: 3000, limit: 20 });
}
const FILTERS = [['L'], ['6'], ['A', 'C', 'E'], ['n', 'q'], ['ZZ'], [], ['SIR'], ['SI'], ['S'], ['GS'], ['6X'], ['7X', 'G'], [''], [' 1 '], ['1', '1'], ['B', 'W', 'Z'],
  ['1', '2', '3', '4', '5', '6', '7'], ['a'], ['FS', 'H'], ['J', 'ZZ']];
for (const spot of [...spots, ...Array.from({ length: 6 }, around)]) {
  for (const service_filter of R.sample(FILTERS, 6)) {
    call('ns.filter', NS, { ...spot, service_filter });
    if (R.chance(0.5)) call('ns.filter', NS, { ...spot, service_filter, accessible_only: true, radius: R.pick([2000, 10000, 40000]) });
    if (R.chance(0.4)) call('ns.filter', NS, { ...spot, service_filter, limit: R.pick([1, 3, 20]), radius: R.pick([3000, 100000]) });
  }
}
for (const s of R.sample(parents, 70)) {
  const own = complexLines(s.stop_id);
  if (own.length === 0) continue;
  call('ns.filter.own', NS, { ...coords(s), service_filter: [R.pick(own)] });
  call('ns.filter.own', NS, { ...near(s, 400), service_filter: R.sample(own, 2).map(l => (R.chance(0.3) ? l.toLowerCase() : l)), accessible_only: R.chance(0.35) });
  call('ns.filter.own', NS, { ...near(s, 600), service_filter: [R.pick(own), R.pick(allRiderLines)], limit: R.pick([1, 5, 20]), radius: R.pick([800, 1500, 4000]) });
}
for (const args of [{ lat: 40.75 }, { lon: -73.98 }, { limit: 3 }, { radius: 500 }, { lat: 40.75, limit: 3 }, { lon: -73.98, accessible_only: true }]) call('ns.missing', NS, args);

// ---------------------------------------------------------------------------------------------
// service_status

const SS = 'service_status';
call('ss.system', SS, {});
for (const line of routeIds) call('ss.route', SS, { line });
for (const line of ['S', 'SIR', 'SI', 'a', 'l', 'sir', 's', '6x', ' 6 ', '6 ', 'ZZ', '10', 'X', '', '  ', 'gs', 'fx', 'N Q', '1,2,3', 'the L', 'L train']) {
  call('ss.spelling', SS, { line });
}

// ---------------------------------------------------------------------------------------------
// subway_alerts

const SA = 'subway_alerts';
const CATEGORIES = [undefined, 'ALL', 'DELAYS', 'SUSPENSIONS', 'REROUTES', 'PLANNED_WORK', 'STATION_NOTICES', 'OTHER'];
const SEVERITIES = [undefined, 'ALL', 'CRITICAL', 'MAJOR', 'MINOR', 'PLANNED'];
const ACTIVE = [undefined, true, false];
const alertArgs = (line, active_only, category, severity) => {
  const args = {};
  if (line !== undefined) args.line = line;
  if (active_only !== undefined) args.active_only = active_only;
  if (category !== undefined) args.category = category;
  if (severity !== undefined) args.severity = severity;
  return args;
};
for (const active of ACTIVE) for (const category of CATEGORIES) for (const severity of SEVERITIES) {
  call('sa.system', SA, alertArgs(undefined, active, category, severity));
}
const quietLines = allRiderLines.filter(l => !alertLines.includes(l));
const alertSample = [...R.sample(alertLines.map(riderName), 10), ...R.sample(quietLines, 3), 'S', 'SIR'];
for (const line of new Set(alertSample)) {
  for (const active of ACTIVE) call('sa.line', SA, alertArgs(line, active));
  // What this line's alerts really are, then combinations picked blindly
  for (const fact of alertFacts.filter(a => a.routes.some(r => riderName(r) === line))) {
    call('sa.line.present', SA, alertArgs(line, fact.active ? R.pick(ACTIVE) : false, fact.category, fact.severity));
    call('sa.line.present', SA, alertArgs(line, fact.active ? undefined : false, R.chance(0.5) ? fact.category : undefined, R.chance(0.5) ? fact.severity : undefined));
  }
  for (let n = 0; n < 6; n++) call('sa.line', SA, alertArgs(line, R.pick(ACTIVE), R.pick(CATEGORIES), R.pick(SEVERITIES)));
}
for (const line of routeIds) call('sa.route', SA, { line, active_only: false });
for (const line of ['a', 'sir', 'SI', '6X', '6x', ' 6 ', 'ZZ', '', '  ', 'gs', 'H', 'FS', 'fx']) {
  call('sa.spelling', SA, { line });
  call('sa.spelling', SA, { line, active_only: false, severity: R.pick(SEVERITIES.slice(1)) });
}
for (const args of [{ category: 'delays' }, { severity: 'major' }, { category: 'NOPE' }, { severity: 'SEVERE' }, { category: '' }, { severity: '' }]) call('sa.enum', SA, args);

// ---------------------------------------------------------------------------------------------
// service_disruptions

const SD = 'service_disruptions';
call('sd.system', SD, {});
for (const severity of SEVERITIES.slice(1)) call('sd.severity', SD, { severity });
for (const line of routeIds) call('sd.line', SD, { line });
for (const line of ['S', 'SIR', 'SI', 'a', 'l', '6x', ' 6 ', 'ZZ', '', '  ', 'gs']) call('sd.line', SD, { line });
for (const fact of activeAlerts) for (const route of fact.routes) {
  call('sd.line.severity', SD, { line: R.pick([route, riderName(route)]), severity: fact.severity });
}
for (const line of R.sample(routeIds, 10)) call('sd.line.severity', SD, { line, severity: R.pick(SEVERITIES.slice(1)) });
// Stations the alerts in effect name (as stop IDs or in their text), then stations in general
for (const name of activePlaces) {
  call('sd.location.active', SD, { location: name });
  call('sd.location.active', SD, { location: R.pick([name.toLowerCase(), beforeDash(name), ...variants(name)]) });
}
for (const name of R.sample(alertStopNames, 30)) call('sd.location.alerts', SD, { location: name });
for (const name of R.sample(names, 50)) call('sd.location.station', SD, { location: name.toLowerCase() });
for (const location of ['soho', 'harlem', 'downtown brooklyn', 'midtown', 'williamsburg', 'astoria', 'the bronx', 'bronx', 'queens', 'manhattan', 'brooklyn',
  'staten island', 'union square', '14th street', '14 st', '114 st', 'times square', 'times sq', '42nd st', '42', 'penn station', 'grand central', 'coney island',
  'jamaica', 'flushing', 'rockaway', 'airport', 'jfk', 'wtc', 'world trade center', 'lower manhattan', 'upper west side', 'chinatown', 'canal', 'canal st',
  'broadway', 'express', 'local', 'shuttle bus', 'elevator', 'delays', 'trains', 'st', 'av', 'the', 'a', '', '  ', 'zzzz', 'atlantis', '!!!', 'x'.repeat(200),
  'What’s Happening', 'accessible', '(accessible)', '[L]', 'l', 'no trains', 'weekend', 'nypd']) {
  call('sd.location.text', SD, { location });
}
for (const fact of activeAlerts) {
  const places = [...fact.stops, ...fact.mentioned];
  if (places.length === 0 || fact.routes.length === 0) continue;
  for (const place of R.sample(places, 3)) {
    call('sd.combo', SD, { line: R.pick(fact.routes), location: place });
    call('sd.combo', SD, { location: place.toLowerCase(), severity: fact.severity });
    call('sd.combo', SD, { line: riderName(R.pick(fact.routes)), location: beforeDash(place), severity: R.pick([fact.severity, 'ALL']) });
  }
}
for (const name of R.sample(alertStopNames, 12)) {
  call('sd.combo.blind', SD, { location: name, line: R.pick(routeIds) });
  call('sd.combo.blind', SD, { location: name.toLowerCase(), severity: R.pick(SEVERITIES.slice(1)) });
}
for (const args of [{ severity: 'major' }, { severity: 'NOPE' }, { severity: '' }]) call('sd.enum', SD, args);

// ---------------------------------------------------------------------------------------------
// elevator_and_escalator_status

const EE = 'elevator_and_escalator_status';
const EQUIPMENT = [undefined, 'elevator', 'escalator', 'all'];
const OUTAGE = [undefined, 'current', 'upcoming', 'all'];
const equipmentArgs = (station, equipment_type, ada_only, outage_type) => {
  const args = {};
  if (station !== undefined) args.station = station;
  if (equipment_type !== undefined) args.equipment_type = equipment_type;
  if (ada_only !== undefined) args.ada_only = ada_only;
  if (outage_type !== undefined) args.outage_type = outage_type;
  return args;
};
for (const type of EQUIPMENT) for (const ada of ACTIVE) for (const outage of OUTAGE) call('ee.filters', EE, equipmentArgs(undefined, type, ada, outage));
for (const station of outageStations) {
  call('ee.station.outage', EE, { station });
  call('ee.station.outage', EE, { station: R.pick([station.toLowerCase(), beforeDash(station), ...variants(station)]) });
  call('ee.station.outage', EE, equipmentArgs(station, R.pick(EQUIPMENT), R.pick(ACTIVE), R.pick(OUTAGE.slice(1))));
  call('ee.station.outage', EE, { station, outage_type: 'all' });
}
for (const station of R.sample(equipmentStations, 110)) call('ee.station.listed', EE, { station });
for (const station of R.sample(equipmentStations, 40)) call('ee.station.listed', EE, equipmentArgs(station.toLowerCase(), R.pick(EQUIPMENT), R.pick(ACTIVE), R.pick(OUTAGE)));
const unlisted = names.filter(n => !equipmentStations.includes(n));
for (const station of R.sample(unlisted, 35)) call('ee.station.other', EE, { station });
for (const station of ['25th st', '125 St', '25 st', '125th street', '5 av', '15 st', '5', '25', 'st', 'av', '1', '86', '86 st', '186 st', 'times square', 'times sq',
  'union square', '34th st', '34 st', 'herald', 'herald sq', 'penn', 'penn station', 'grand central', '42 st', '42', '242 st', 'canal', 'canal st', 'fulton',
  'atlantic', 'barclays', 'jay st', 'court sq', 'jamaica', 'flushing', 'coney island', 'world trade center', 'wtc', 'oculus', 'path', 'lirr',
  '', '  ', 'zzzz', 'atlantis', '!!!', '-', '/', 'a', 'e', 'x'.repeat(200), 'ST', 'Street', 'avenue', "st. george", 'st george', 'bay', 'park', 'center', 'ctr']) {
  call('ee.station.words', EE, { station });
  if (R.chance(0.4)) call('ee.station.words', EE, equipmentArgs(station, R.pick(EQUIPMENT), R.pick(ACTIVE), R.pick(OUTAGE)));
}
for (const args of [{ equipment_type: 'Elevator' }, { equipment_type: 'lift' }, { outage_type: 'CURRENT' }, { outage_type: 'planned' }, { equipment_type: '' }, { outage_type: '' }]) {
  call('ee.enum', EE, args);
}

// ---------------------------------------------------------------------------------------------
// Every tool: empty objects, empty strings, nulls, keys nobody asked for

const FIELDS = {
  find_station: { query: 'times sq' },
  next_trains: { station: 'times sq', stop_id: '127', direction: 'uptown', limit: 3, line: '1', to: '96 st', to_stop_id: '120' },
  service_status: { line: 'L' },
  subway_alerts: { line: 'L', active_only: false, category: 'DELAYS', severity: 'MAJOR' },
  station_transfers: { station: 'union sq', stop_id: '635', line: 'L' },
  nearest_station: { lat: 40.7359, lon: -73.9911, limit: 3, radius: 800, accessible_only: true, service_filter: ['L'] },
  service_disruptions: { line: 'L', location: 'union sq', severity: 'MAJOR' },
  elevator_and_escalator_status: { station: '125 St', equipment_type: 'elevator', ada_only: true, outage_type: 'all' }
};
for (const [tool, fields] of Object.entries(FIELDS)) {
  call('edge.empty', tool, {});
  call('edge.null_args', tool, null);
  call('edge.full', tool, fields);
  call('edge.extra_keys', tool, { ...fields, unexpected: 'value', another: 1, nested: { a: [1, 2] }, __proto__x: true });
  call('edge.extra_keys', tool, { unexpected: 'value' });
  for (const [field, value] of Object.entries(fields)) {
    call('edge.null_field', tool, { ...fields, [field]: null });
    call('edge.null_field', tool, { [field]: null });
    if (typeof value === 'string') {
      call('edge.empty_string', tool, { ...fields, [field]: '' });
      call('edge.empty_string', tool, { [field]: '' });
      call('edge.blank_string', tool, { ...fields, [field]: '   ' });
    }
    const rest = { ...fields };
    delete rest[field];
    call('edge.without', tool, rest);
    call('edge.only', tool, { [field]: value });
  }
  call('edge.all_null', tool, Object.fromEntries(Object.keys(fields).map(field => [field, null])));
  call('edge.all_empty', tool, Object.fromEntries(Object.entries(fields).filter(([, v]) => typeof v === 'string').map(([field]) => [field, ''])));
}

await finish();

// ---------------------------------------------------------------------------------------------
// Mark what the MCP input schema rejects, then write (and exit)

async function finish() {
  process.chdir(REPO); // the server's modules load src/schemas relative to the working directory
  const { createMcpServer } = await import(pathToFileURL(path.join(REPO, 'dist/src/index.js')).href);
  const registered = createMcpServer()._registeredTools;
  let invalid = 0;
  for (const step of calls) {
    const schema = registered[step.tool]?.inputSchema;
    if (!schema) throw new Error(`no input schema for ${step.tool}`);
    if (!schema.safeParse(step.args).success) { step.valid = false; invalid++; }
  }

  const script = [{ op: 'corpus', name: corpus.name }, ...calls, { op: 'logs' }];
  const outPath = path.resolve(outScript);
  const bytes = writeJsonl(outPath, script);
  const byTool = {};
  for (const step of calls) byTool[step.tool] = (byTool[step.tool] ?? 0) + 1;
  console.log(`${path.relative(REPO, outPath)}: ${calls.length} calls (${invalid} not valid for the MCP schema), ${bytes} bytes`);
  console.log(`  ${Object.entries(byTool).map(([tool, n]) => `${tool}=${n}`).join(' ')}`);
  process.exit(0);
}
