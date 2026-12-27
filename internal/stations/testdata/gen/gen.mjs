// Generates internal/stations/testdata/golden/*.json.gz (gzipped JSON; csv.json is small and stays
// plain) from the TypeScript build.
//
//   node internal/stations/testdata/gen/gen.mjs       (cwd = repository root, after `npm run build`)
//
// The TypeScript reads cache/gtfs_regular/*.txt and cache/stations/stations.json relative to
// the working directory. This script gives it a temporary working directory that holds the
// copies kept in testdata/gtfs and testdata/stations, so the Go tests and the TypeScript run
// on the same files. The repository's cache/ is not read or written, and fetch is disabled.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import zlib from 'node:zlib';
import crypto from 'node:crypto';
import { pathToFileURL } from 'node:url';

const repo = process.cwd();
const testdata = path.join(repo, 'internal/stations/testdata');
const built = name => pathToFileURL(path.join(repo, 'dist/src', name)).href;

let fetchCalls = 0;
globalThis.fetch = () => { fetchCalls++; throw new Error('network is not allowed in golden generation'); };

// A working directory with fresh caches made from testdata
const work = fs.mkdtempSync(path.join(os.tmpdir(), 'stations-golden-'));
fs.mkdirSync(path.join(work, 'cache/gtfs_regular'), { recursive: true });
fs.mkdirSync(path.join(work, 'cache/stations'), { recursive: true });
for (const file of ['stops.txt', 'transfers.txt', 'routes.txt']) {
  fs.copyFileSync(path.join(testdata, 'gtfs', file), path.join(work, 'cache/gtfs_regular', file));
}
fs.writeFileSync(path.join(work, 'cache/gtfs_regular/.timestamp'), String(Date.now()));
const stationsFile = JSON.parse(fs.readFileSync(path.join(testdata, 'stations/stations.json'), 'utf-8'));
fs.writeFileSync(path.join(work, 'cache/stations/stations.json'), JSON.stringify({ ...stationsFile, fetchedAt: Date.now() }));
process.chdir(work);

const { StationMatcher, ensureDataLoaded, getStopsData, getTransfersData, getRoutesData, getStopName, isKnownStop } =
  await import(built('services/stationService.js'));
const info = await import(built('services/stationInfoService.js'));
const { parseCSV } = await import(built('utils/csvParser.js'));
const { calculateDistance } = await import(built('utils/index.js'));

await ensureDataLoaded();
await info.ensureStationInfoLoaded();
process.chdir(repo);
fs.rmSync(work, { recursive: true });

const stops = getStopsData();
const parents = stops.filter(s => s.location_type === '1');
if (stops.length !== 1488 || parents.length !== 496) throw new Error(`unexpected stops.txt: ${stops.length} rows, ${parents.length} stations`);

// Deterministic random numbers (mulberry32)
function rng(seed) {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6D2B79F5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}
const random = rng(496);
const int = n => Math.floor(random() * n);
const pick = list => list[int(list.length)];
const shuffle = list => {
  const out = [...list];
  for (let i = out.length - 1; i > 0; i--) {
    const j = int(i + 1);
    [out[i], out[j]] = [out[j], out[i]];
  }
  return out;
};
const outcome = fn => {
  try {
    return fn();
  } catch (e) {
    return { throws: e.name };
  }
};
const sha256 = text => crypto.createHash('sha256').update(text).digest('hex');

const sizes = {};
// Golden files are gzipped, except the one small enough to read comfortably as it is
const PLAIN = new Set(['csv.json']);
function write(name, data, count) {
  const json = JSON.stringify(data) + '\n';
  const file = path.join(testdata, 'golden', PLAIN.has(name) ? name : `${name}.gz`);
  fs.writeFileSync(file, PLAIN.has(name) ? json : zlib.gzipSync(json, { level: 9 }));
  sizes[path.basename(file)] = `${count} cases, ${(fs.statSync(file).size / 1024).toFixed(0)} KB (${(Buffer.byteLength(json) / 1024).toFixed(0)} KB of JSON)`;
}

// ====================================================================== matching.json
const queries = new Set();
const add = q => queries.add(q);
const ordinal = n => {
  const s = String(n), last = n % 10, teens = n % 100 >= 11 && n % 100 <= 13;
  return s + (teens ? 'th' : last === 1 ? 'st' : last === 2 ? 'nd' : last === 3 ? 'rd' : 'th');
};
const SPELLED = ['first', 'second', 'third', 'fourth', 'fifth', 'sixth', 'seventh', 'eighth', 'ninth', 'tenth'];
const EXPANSIONS = [
  [/\bSt\b/g, 'Street'], [/\bSts\b/g, 'Streets'], [/\bAv\b/g, 'Ave'], [/\bAv\b/g, 'Avenue'], [/\bAvs\b/g, 'Avenues'],
  [/\bSq\b/g, 'Square'], [/\bCtr\b/g, 'Center'], [/\bPk\b/g, 'Park'], [/\bHts\b/g, 'Heights'], [/\bPkwy\b/g, 'Parkway'],
  [/\bBlvd\b/g, 'Boulevard'], [/\bWash\b/g, 'Washington'], [/\bRd\b/g, 'Road'], [/\bPl\b/g, 'Place'],
  [/^W\b/, 'West'], [/^E\b/, 'East'], [/\bSt\b/g, 'St.'], [/\bAv\b/g, 'Av.'], [/\bSq\b/g, 'Sq.']
];

for (const stop of parents) {
  const name = stop.stop_name;
  add(name);
  add(name.toLowerCase());
  add(name.toUpperCase());
  const words = name.split(/[\s\-\/]+/).filter(Boolean);
  add(words[0]);
  add(words.slice(0, 2).join(' '));
  add(words[words.length - 1]);
  add(words.slice(-2).join(' '));
  add(StationMatcher.normalizeStationName(name));
  add(name.replace(/[\-\/]/g, ' '));
  add(name.replace(/-/g, ' - '));
  add(`  ${name}  `);
  add(name.replace(/ /g, '  '));
  add(name.split('-')[0]);
  if (name.includes('-')) add(name.split('-').slice(1).join('-'));
  for (const [pattern, replacement] of EXPANSIONS) {
    const variant = name.replace(pattern, replacement);
    if (variant !== name) add(variant);
  }
  // 34 St → 34th St, 34th street, thirty... (digits only); 5 Av → fifth av
  const ordinals = name.replace(/\b(\d+)\b/g, (_, n) => ordinal(Number(n)));
  if (ordinals !== name) {
    add(ordinals);
    add(ordinals.toLowerCase().replace(/\bst\b/g, 'street').replace(/\bav\b/g, 'avenue'));
  }
  const spelled = name.replace(/\b(\d+)\b/g, (digits, n) => (Number(n) >= 1 && Number(n) <= 10 ? SPELLED[Number(n) - 1] : digits));
  if (spelled !== name) add(spelled);
  // Prefixes: 1-4 characters of the name and of each word
  for (const word of [name, ...words]) {
    for (let length = 1; length <= 4; length++) add(word.slice(0, length).toLowerCase());
  }
  if (name.includes("'")) {
    add(name.replace(/'/g, '’'));
    add(name.replace(/'/g, ''));
  }
}

// Aliases, and near misses of them
for (const alias of ['wtc', 'WTC', ' Wtc ', 'grand central terminal', 'Grand Central Terminal', 'citi field', 'Citi Field',
  'atlantic terminal', 'ATLANTIC TERMINAL', 'world trade center', 'wtc cortlandt', 'grand central', 'citi', 'atlantic',
  'mets', 'willets', 'jfk', 'JFK', 'jfk airport', 'lga', 'penn', 'penn station', 'port authority', 'herald', 'herald square',
  'union square', 'times square', 'Times Sq', 'columbus circle', 'barclays', 'barclays center', 'yankee stadium',
  'coney island', 'rockefeller center', 'bryant park', 'world trade', 'trade center', 'fulton', 'jay street', 'metrotech',
  'broadway junction', 'broadway', 'lex', 'lexington', 'lexington ave', 'canal', 'canal street', 'wall street', 'wall st',
  'constructor', '__proto__', 'toString', 'hasOwnProperty', 'prototype', 'valueOf']) add(alias);

// Numbers alone and as streets and avenues
for (let n = 0; n <= 250; n++) {
  add(String(n));
  if (n % 3 === 0) {
    add(`${n} st`);
    add(`${ordinal(n)} street`);
    add(`${ordinal(n)} st`);
    add(`${n} street`);
  }
  if (n <= 25) {
    add(`${n} av`);
    add(`${ordinal(n)} ave`);
    add(`${n} avenue`);
    add(`e ${n} st`);
    add(`W ${ordinal(n)} St`);
    add(`west ${n} street`);
  }
}
for (const word of SPELLED) {
  for (const suffix of ['', ' av', ' ave', ' avenue', ' st', ' street', ' Avenue', ' St.']) add(word + suffix);
  add(word.toUpperCase() + ' AVENUE');
}
// Street ranges
for (const q of ['182-183 sts', '182 st', '183rd st', '182-183', '182 183', '47-50 sts', '47 st', '50th st', '47-50', '50 street',
  '49 st', '47-50 Sts-Rockefeller Ctr', '81 St-Museum of Natural History', '81st', 'museum', '163 St-Amsterdam Av', '15 St-Prospect Park',
  '4 Av-9 St', '9 st', '4 av', 'av', 'st', 'sts', 'avs', 'sq', 'ctr', 'pk', 'hts', 'pkwy', 'blvd', 'wash', 'ave', 'street', 'avenue',
  'square', 'center', 'park', 'heights', 'parkway', 'boulevard', 'washington', 'west', 'east', 'w', 'e', 'W 4', 'w 4 st', 'w4', 'e 180',
  'E 180 St', 'w.', 'e.', 'W. 4th St.', 'St. George', 'st george', 'saint george', "Prince's Bay", 'Prince’s Bay', 'Princes Bay',
  "prince's", 'Union Sq.', 'union sq', '14 st-union sq', '14 St - Union Sq', '14th street union square', 'Union Square 14th Street',
  'B\'way', "O'Hare", 'Forest Hills (71 Av)', '(71 av)', 'forest hills 71', 'Lexington Av/59 St', 'lexington av 59 st', 'lex/59',
  '59/lex', '59 st lexington', 'Myrtle-Wyckoff Avs', 'myrtle wyckoff', 'wyckoff', 'myrtle', 'Ocean Pkwy', 'ocean parkway',
  'Eastern Pkwy-Brooklyn Museum', 'eastern parkway', 'Jackson Hts-Roosevelt Av', 'jackson heights', 'roosevelt', 'roosevelt island',
  '2 av', 'second av', '2nd ave', '2nd avenue', 'Second Avenue', '1 av', '1st av', 'first avenue', '3 av', 'third ave', '3 Av-149 St',
  '5 Av/53 St', '5 av', 'fifth avenue', '5th ave', '5th avenue 53rd street', '7 av', 'seventh avenue', '8 av', 'eighth avenue',
  '57 st', '57 St-7 Av', '57th', '57th street', '57th st 7th ave', '23 st', '23rd st', '23rd', '23', '14 st', '14th st', '14th',
  '42 st', '42nd st', '42nd street', '42', '242', '242 st', '34 st', '34th street', '34', '125 st', '125th', '125', '25 st', '25th st',
  '96', '96 st', '96th', '72', '72nd', '86 st', '86th st', '116', '116th', '145', '145 st', '168', '168th st', '207', '207 st',
  '1', '2', '3', '7', 'a', 'b', 'c', 'x', 'z', 'q', 'n', 'r', 'aa', 'ab', 'zz', 'st.', 'av.', 'a.', '1.', '1st', '2nd', '3rd', '4th',
  '11th', '12th', '13th', '21st', '22nd', '101st', '1st st', '0', '00', '000', '0 st', '001', '1e3', '1.5', '-1', '+1',
  'xyzzy', 'qwerty', 'nonexistent station', 'asdfghjkl', 'the', 'and', 'of', 'station', 'stop', 'subway', 'train', 'nyc', 'new york',
  'manhattan', 'brooklyn', 'queens', 'bronx', 'staten island', 'airport', 'stadium', 'college', 'university', 'hospital', 'beach',
  'island', 'bridge', 'hall', 'city hall', 'brooklyn bridge', 'brooklyn bridge city hall', 'chambers', 'bowling green', 'south ferry',
  'whitehall', 'world', 'cortlandt', 'rector', 'houston', 'spring', 'prince', 'bleecker', 'astor', 'christopher', 'franklin',
  'dekalb', 'DeKalb Av', 'nevins', 'hoyt', 'borough hall', 'court', 'court sq', 'court square', 'court st', 'queensboro', 'queens plaza',
  'plaza', 'hudson yards', '34 St-Hudson Yards', 'hudson', 'yards', 'flushing', 'main st', 'flushing main', 'mets-willets point',
  'far rockaway', 'rockaway', 'rockaway park', 'beach 116', 'broad channel', 'howard beach', 'ozone park', 'lefferts', 'jamaica',
  'jamaica center', 'sutphin', 'parsons', 'archer', 'van cortlandt', 'van cortlandt park', 'woodlawn', 'wakefield', 'pelham',
  'pelham bay', 'pelham bay park', 'eastchester', 'dyre', 'inwood', 'inwood 207', 'dyckman', 'harlem', 'harlem 148', 'tottenville',
  'st george', 'new dorp', 'great kills', 'eltingville', 'annadale', 'huguenot', 'pleasant plains', 'richmond valley', 'arthur kill',
  '', ' ', '   ', '\t', '\n', '\u00a0', '\u3000', '\ufeff', '.', '..', '...', "'", '’', "''", '()', '(', ')', '-', '--', '/', '//', '-/-', ' - ',
  '.-.', "'-'", '( )', '(.)', '- st', 'st -', '.st.', '-st-', '/st/', 'st/av', 'st-av', 'av-st', 'a-b', 'a/b', 'a b',
  'Tİmes Sq', 'tİmes square', 'İ', 'ı', 'TIMES SQ', 'times\u00a0sq', 'times\u2003sq-42\u2003st', 'times sq\u201342 st', 'times sq—42 st',
  'Straße', 'strasse', 'ΣΤΑΘΜΟΣ', 'σταθμός', 'ｔｉｍｅｓ　ｓｑ', '时代广场', '🚇', '🚇 times sq', 'times sq 🚇', 'café', 'Cafe', 'naïve',
  'ﬁrst av', 'ﬁfth avenue', '１４ st', '14\u00a0st', '14\tst', '14\nst', '14 \n st', 'ſt', 'ſquare', 'K', 'K st', '\u212a',
  'Times Sq-42 St\u0000', 'times sq-42 st ', ' times sq-42 st', 'times  sq-42  st', 'TIMES SQ-42 ST', 'times sq - 42 st', 'times sq–42 st',
  'grand central-42 st', 'Grand Central - 42 St', 'grand central 42', 'grand central 42nd street', 'grand central terminal ',
  'grand  central  terminal', 'wtc ', 'w t c', 'WTC Cortlandt', 'World Trade Center', 'atlantic av-barclays ctr', 'Atlantic Av - Barclays Ctr',
  'atlantic avenue barclays center', 'atlantic ave', 'Mets-Willets Point', 'mets willets', 'willets point', 'Citi  Field',
  '1 2 3', 'a b c', 'st st st', 'av av', 'street street', 'th', 'nd', 'rd', '1th', '2st', '3nd', '1stst', '1st2nd', '12th-13th sts',
  '12-13 sts', '12 - 13 sts', '1-2 sts', '10-20 Sts', '10-20 sts.', 'first-second sts', 'first second', 'firsts', 'tenthly', 'ninth-tenth',
  'eleventh', 'twelfth', 'fifth-avenue', 'FIFTH', 'Fifth', 'fifth.', "fifth's", 'w first st', 'e tenth st', 'east tenth street',
  'wash sq', 'washington sq', 'washington square', 'W 4 St-Wash Sq', 'w 4 st wash sq', 'west 4th street washington square', 'west 4',
  'west fourth', 'west fourth street', 'W Fourth St', 'e 105 st', 'east 105th street', 'E 105', 'e105', 'w 8 st', 'w 8', 'W 8 St-NY Aquarium',
  'aquarium', 'ny aquarium', 'new york aquarium', 'wave', 'ave x', 'avenue x', 'Avenue X', 'av x', 'ave u', 'Avenue U', 'avenue h',
  'Avenue H', 'ave h', 'av h', 'avenue', 'Avenue N', 'Avenue P', 'Avenue M', 'Avenue J', 'Avenue I', 'aves', 'ave.', 'Ave. U'
]) add(q);

// One, two and three letters and digits
const alphabet = 'abcdefghijklmnopqrstuvwxyz';
for (const a of alphabet) {
  add(a);
  add(a.toUpperCase());
}
for (let i = 0; i < 150; i++) add(pick(alphabet) + pick(alphabet));
for (let i = 0; i < 300; i++) add(pick(alphabet) + pick(alphabet) + pick(alphabet));
for (let i = 0; i < 100; i++) add(pick(alphabet) + pick('0123456789') + pick(alphabet));
for (let i = 0; i < 100; i++) add(String(int(10)) + pick(alphabet) + pick(alphabet));
for (let i = 0; i < 100; i++) add(String(int(1000)).padStart(3, '0'));
// Random pairs of words from the names (often no match, sometimes a contains-match)
const allWords = [...new Set(parents.flatMap(s => s.stop_name.split(/[\s\-\/]+/)))];
for (let i = 0; i < 400; i++) add(`${pick(allWords)} ${pick(allWords)}`.toLowerCase());
for (let i = 0; i < 150; i++) add(`${pick(allWords)}-${pick(allWords)}`);
// Substrings of names that start mid-word (must not match at a word start)
for (let i = 0; i < 300; i++) {
  const name = pick(parents).stop_name.toLowerCase();
  const start = int(name.length), length = 2 + int(8);
  add(name.slice(start, start + length));
}
// Typos: drop or double one character
for (let i = 0; i < 300; i++) {
  const name = pick(parents).stop_name;
  const at = int(name.length);
  add(random() < 0.5 ? name.slice(0, at) + name.slice(at + 1) : name.slice(0, at) + name[at] + name.slice(at));
}

const complexOf = stopId => info.getStationInfo(stopId)?.complexId;
const matchRows = matches => matches.map(m => [m.stop_id, m.score, m.matchType, m.isHub]);
const groupRows = groups => groups.map(g => [g.name, g.stopIds, g.score, g.matchType]);
// Every match must carry the fields of its stops.txt row
const stopById = new Map(stops.map(s => [s.stop_id, s]));
const matching = [...queries].map(query => {
  const matches = StationMatcher.findBestMatches(query, stops);
  for (const m of matches) {
    const row = stopById.get(m.stop_id);
    if (m.stop_name !== row.stop_name || m.location_type !== '1' || m.parent_station !== row.parent_station ||
        m.stop_lat !== row.stop_lat || m.stop_lon !== row.stop_lon) throw new Error(`match of "${query}" differs from its stop row`);
  }
  return [
    query,
    StationMatcher.normalizeStationName(query),
    matchRows(matches),
    groupRows(StationMatcher.groupByComplex(matches, complexOf)),
    groupRows(StationMatcher.groupByName(matches))
  ];
});
write('matching.json', { queries: matching }, matching.length);

// groupByComplex without the station list (every stop its own group), on a sample
const noComplex = matching.filter(([, , matches]) => matches.length > 1).slice(0, 300).map(([query]) =>
  [query, groupRows(StationMatcher.groupByComplex(StationMatcher.findBestMatches(query, stops), () => undefined))]);

// normalizeStationName on text that is not a station name (alert texts, odd characters)
const normalizeInputs = [
  '[A] trains are running with delays in both directions after NYPD responded to someone on the tracks at W 4 St-Wash Sq.',
  'Southbound [Q] trains skip 34 St-Herald Sq, 28 St, 23 St, 14 St-Union Sq.\nFor service to these stations, take the [N] or [R].',
  'In Manhattan, downtown [1] trains skip 28th St., 23rd St. and 18th St (first/last trains: 1st Av-2nd Av)',
  '47-50 Sts-Rockefeller Ctr; 182-183 Sts; 12-13 sts; 1-2 Sts;3-4 sts', 'E 180 St / W 181 St', 'e.g. St. Mark\'s Pl', 'W', 'E', 'w', 'e', 'we', 'ew',
  'W-4', 'E-5', 'W/E', 'w w w', 'e e e', 'W.4th', 'E. 5th', ' W 4', '\tE 5', 'west', 'East', '1st', '2nd', '3rd', '4th', '5th', '10th', '11th', '21st',
  '1ST AVE', '2ND AV', '3RD AVE.', '100TH ST', 'first', 'First', 'FIRST', 'firstly', 'thefirst', 'first-class', 'first.class', "first's",
  'second.', 'third,', 'fourth;', 'fifth:', 'sixth!', 'seventh?', 'eighth/', 'ninth-', 'tenth_', '_tenth', 'tenth9', '9tenth',
  'av', 'ave', 'aves', 'avenue', 'av.', 'ave.', 'AV', 'AVE', 'Av-', '-Av', 'av1', '1av', '1 av', 'st', 'sts', 'St', 'ST', 'st.', '1st.', 'st1',
  'pkwy', 'Pkwy', 'blvd', 'Blvd.', 'sq', 'Sq', 'sq.', 'ctr', 'Ctr', 'pk', 'Pk', 'pks', 'hts', 'Hts', 'wash', 'Wash', 'washing', 'car wash',
  'a-b', 'a/b', 'a\\b', 'a(b)c', '(a)', '((a))', 'a.b', "a'b", 'a’b', 'a‘b', 'a`b', 'a"b', 'a  b', 'a\tb', 'a\nb', 'a\r\nb', 'a\u00a0b', 'a\u2003b',
  'a\u200bb', 'a\ufeffb', '\ufeffa', 'a\ufeff', 'a\u2028b', 'a\u0085b', 'a\u180eb', 'a_b', 'a+b', 'a&b', 'A & B', 'Uptown & The Bronx',
  'İstanbul', 'ISTANBUL', 'ıstanbul', 'ΟΔΟΣ', 'ΟΔΟΣ ΟΔΟΣ', 'ὈΔΥΣΣΕΎΣ', 'ΑΣ', 'ΑΣ.', 'ΑΣ Β', 'Σ', 'ΣΣ', 'ΑΣΑ', 'Α.Σ', "Α'Σ", 'aΣ', '1Σ', 'ǅ', 'ß', 'ẞ',
  'ﬁ', 'Ǆ', 'Ω', 'K', 'Å', 'É', 'é', 'Ñ', 'ａｂｃ', '１２３', '١٢٣', '1²', 'x²', '½', 'Ⅳ', '👍🏽', '🇺🇸', 'a\u0301', 'A\u0301', '\ud83d\ude00st',
  '   ', '', '.', '....', '-', '----', '/', '()', 's.t.', "s't", 'a.v.e', 'A.V.E.', 's-t', '1-st', '1 st', '1-2', '1-2 st', '1-2 sts', '1 -2 sts',
  '1- 2 sts', '1-2  sts', '1-2 STS', '1-2 Sts.', '1-2-3 sts', '01-02 sts', '1-2 stsx', 'x1-2 sts', '1x-2 sts', '1-2x sts', '-1-2 sts', '1--2 sts',
  '0th', '00th', '1 th', 'th1', '1thx', '1ST2ND', '1st-2nd', '1st 2nd', '11st', '12nd', '13rd', '1stst', '1ststreet', '1 st st', 'st st',
  'Av Av', 'ave ave', 'avenue av', 'st av sq ctr pk hts wash pkwy blvd', 'ST AV SQ CTR PK HTS WASH PKWY BLVD', 'w e', 'e w', 'w-e', 'w4', 'e5',
  'W 4 St-Wash Sq', 'West 4th St', 'Jackson Hts-Roosevelt Av', '42 St-Bryant Pk', 'Forest Hills (71 Av)', 'Ocean Pkwy Blvd', '  spaces  ',
  '1st Avenue', 'Herald Sq', '34 St', 'Lexington Av', 'Myrtle-Wyckoff Avs', 'Lexington Av/59 St', 'x'.repeat(2000), 'st '.repeat(500), '1st '.repeat(300),
  '-'.repeat(1000), ' '.repeat(1000) + 'a', 'a' + ' '.repeat(1000), '\u00a0'.repeat(50) + 'st' + '\u00a0'.repeat(50)
].map(text => [text, StationMatcher.normalizeStationName(text)]);
// Random strings over a small alphabet that triggers the rules
const pieces = ['st', 'av', 'ave', 'sts', 'sq', 'w', 'e', '1', '2', '10', '12', 'th', 'nd', 'rd', 'first', 'tenth', '-', '/', ' ', ' ', '.', "'", '(', ')',
  'pk', 'wash', 'x', 'St', 'Av', '\u00a0', '’', 'ctr', 'hts', 'pkwy', 'blvd', '_', 'İ', 'Σ'];
for (let i = 0; i < 3000; i++) {
  let text = '';
  const n = 1 + int(8);
  for (let j = 0; j < n; j++) text += pick(pieces);
  normalizeInputs.push([text, StationMatcher.normalizeStationName(text)]);
}
write('normalize.json', { cases: normalizeInputs, groupByComplexWithoutStationList: noComplex }, normalizeInputs.length + noComplex.length);

// ====================================================================== stops.json
const unknownIds = ['', 'N', 'S', 'NN', 'SS', 'NS', '999', '999N', '999S', 'H19N', 'H19', '635n', '635s', '635X', '635NN', '635NS', ' 635', '635 ',
  'R16N', 'r16', 'R16n', 'abc', 'abcN', 'abcS', 'constructor', '__proto__', 'toString', 'N635', '6', '63', '\u0130', '635\u00a0', '😀N', 'N😀'];
const stationInfos = {};
for (const stop of parents) stationInfos[stop.stop_id] = info.getStationInfo(stop.stop_id) ?? null;
const stopRows = [...stops.map(s => s.stop_id), ...unknownIds].map(id => [
  id,
  getStopName(id),
  isKnownStop(id),
  info.getStationInfo(id)?.stopId ?? null,
  info.getComplexStations(id).map(s => s.stopId),
  info.getComplexRoutes(id),
  info.directionLabel(id),
  complexOf(id) ?? null
]);
write('stops.json', {
  counts: { stops: stops.length, transfers: getTransfersData().length, routes: getRoutesData().length },
  // sha256 of JSON.stringify(rows): every row, every column, in file order
  sha256: {
    stops: sha256(JSON.stringify(stops)),
    transfers: sha256(JSON.stringify(getTransfersData())),
    routes: sha256(JSON.stringify(getRoutesData()))
  },
  stationInfos,
  stops: stopRows
}, stopRows.length);

// ====================================================================== directions.json
const labels = [...new Set(Object.values(stationInfos).filter(Boolean).flatMap(s => [s.northLabel, s.southLabel]))];
const directions = new Set();
const forms = base => [
  base, base.toLowerCase(), base.toUpperCase(), `${base}-bound`, `${base} bound`, `${base}bound`, `${base}-Bound`, `${base} BOUND`,
  `${base} - bound`, `${base}--bound`, `to ${base}`, `to the ${base}`, `towards ${base}`, `toward ${base}`, `Toward the ${base}`,
  `TO THE ${base}`, `the ${base}`, `  ${base}  `, `to  the  ${base}-bound`, `${base} bound `, `towards the ${base} bound`
];
for (const label of labels) for (const form of forms(label)) directions.add(form);
for (const base of ['n', 's', 'N', 'S', 'north', 'south', 'North', 'SOUTH', 'e', 'w', 'east', 'west', 'northeast', 'up', 'down', 'uptown', 'downtown',
  'Uptown', 'DOWNTOWN', 'manhattan', 'brooklyn', 'queens', 'bronx', 'the bronx', 'staten island', 'coney', 'coney island', 'island', 'in', 'out',
  'inbound', 'outbound', 'Inbound', 'OUTBOUND', 'last stop', 'last', 'stop', 'far rockaway', 'rockaway', 'jamaica', '8 av', 'canarsie',
  'uptown & the bronx', 'uptown and the bronx', '& the', '&', 'the', 'to', 'toward', 'towards', 'bound', 'x', 'manhattan/queens', 'hudson yards',
  'grand central', 'times square', 'flushing', 'crosstown', 'local', 'express', 'bronx bound trains', 'northern', 'southern']) {
  for (const form of forms(base)) directions.add(form);
}
for (const d of ['', ' ', '\t\n', '\u00a0', 'bound', 'Bound', 'BOUND', '-bound', ' bound', '- bound', ' - bound', '--bound', 'bound-', 'bound ', 'bounds',
  'boundbound', 'bound bound', 'bound-bound', 'inboundbound', 'inbound bound', 'inbound-bound', 'in bound', 'in-bound', 'out bound', 'out-bound',
  'in  bound', 'inbound ', ' inbound', 'INBOUND', 'InBound', 'inbounds', 'xinbound', 'unbound', 'rebound', 'northbound', 'southbound', 'Northbound',
  'NORTHBOUND', 'north-bound', 'north bound', 'North Bound', 'northbound ', 'northbounder', 'nbound', 'n-bound', 'n bound', 'sbound', 's-bound',
  'N-BOUND', 'S BOUND', 'to n', 'to the north', 'towards south', 'toward the south', 'the north', 'north.', 'n.', 'nb', 'sb', 'no', 'so',
  'to', 'to ', 'to the', 'to the ', 'the', 'the ', 'towards', 'towards ', 'toward', 'to to', 'to to to bronx', 'the the bronx', 'to the the to bronx',
  'tothe bronx', 'to thebronx', 'totheBronx', 'to\tthe\nbronx', 'to\u00a0the\u00a0bronx', 'to\u2003the\u2003bronx', 'towardss bronx', 'tow bronx',
  'toward- bronx', 'to-the-bronx', 'to the bronx-bound', 'To The Bronx Bound', 'to bound', 'to the bound', 'the bound', 'to inbound', 'the outbound',
  'to -bound', 'bronx -bound', 'bronx- bound', 'bronx - - bound', 'bronx\u00a0bound', 'bronx\u00a0-\u00a0bound', 'bronx\u2003bound', 'bronx\u2011bound',
  'bronx\u2013bound', 'bronx—bound', 'bronx_bound', 'bronx.bound', 'bronx,bound', 'bronx/bound', 'bronxbound', 'bronxbounds', 'bronx bound.',
  'bronx bound!', 'bronx-bound train', 'bound bronx', 'bound for the bronx', 'bronx\nbound', 'bronx\r\nbound', 'bronx\tbound', 'bronx\ufeffbound',
  'manhattan' + '-'.repeat(50) + 'bound', 'manhattan' + ' '.repeat(50) + 'bound', 'manhattan' + '- '.repeat(40) + 'bound', '-'.repeat(60) + 'bound',
  'manhattan' + '-'.repeat(2000) + 'bound', 'manhattan' + '-'.repeat(2000), '-'.repeat(2000), ' -'.repeat(1000) + 'x', 'manhattan' + '-'.repeat(2000) + 'boun',
  'İnbound', 'İN', 'N\u0307', 'ｎ', 'Ｎorth', 'ΝΟΤΙΟΣ', 'norte', 'süd', 'north🚇', '🚇', 'Queens', 'QUEENS', 'queens.', 'queen', 'que', 'q', 'ns', 'sn',
  'n s', 'north south', 'north/south', 'n/s', 'n,s', 'N S', 'both', 'all', 'any', 'either', '*', '?', '%', 'null', 'undefined', '0', '1', 'true',
  'Uptown & The Bronx', 'uptown & the bronx-bound', 'Uptown & Queens', 'uptown & queens bound', 'Court Square', 'court sq', 'Rockaway Park',
  'rockaways', 'Rockaways', 'Far Rockaway-bound', 'Van Cortlandt', 'van cortlandt park', 'New Lots', 'new lots av', 'Pelham Bay', 'pelham bay park',
  'Franklin Av', 'franklin avenue', 'West Side', 'westside', 'west', 'Westbound', 'westbound', 'west bound', 'eastbound', 'Ferry', 'ferry',
  'South Shore', 'south shore', 'shore', 'Tottenville', 'Middle Village', 'village', 'Prospect Park', 'park', 'Ozone Park', 'ozone', 'Harlem',
  'Woodlawn', 'Eastchester', 'Flatbush', 'Astoria', 'Bay Ridge', 'bay', 'ridge', 'Canarsie', 'Jamaica', 'Hudson Yards', 'Grand Central',
  'Times Square', 'times sq', 'Last Stop', 'last stop', 'LAST STOP', 'Last Stop-bound']) directions.add(d);
const directionList = [...directions];

const platforms = stops.filter(s => s.location_type !== '1').map(s => s.stop_id);
const samplePlatforms = [...new Set([
  ...platforms.filter((_, i) => i % 9 === 0),
  '725N', '725S', '726N', '726S', 'D43N', 'D43S', '635N', '635S', '902N', '902S', 'L03N', 'L03S', 'R16N', 'R16S', 'A27N', 'H19N', 'S31N', 'S31S', 'S09N',
  '101N', '101S', '701N', '701S', 'R01N', 'R01S', 'H11N', 'H11S', 'H15N', 'L29S', 'G22N', 'G22S', '901N', 'A65S', 'D01N',
  '999N', '999S', 'N', 'S', '', '635', '725', 'abcN', 'abcS', '635n', '635NN', '635NS', 'R16'
])];
const directionRows = directionList.map(requested => [
  requested,
  info.normalizeDirection(requested),
  info.compassDirection(requested),
  samplePlatforms.map(id => (info.directionMatches(id, requested) ? '1' : '0')).join('')
]);
write('directions.json', { platforms: samplePlatforms, directions: directionRows }, directionRows.length * (2 + samplePlatforms.length));

// ====================================================================== lines.json
const routeIds = getRoutesData().map(r => r.route_id);
const oddLines = ['', ' ', 'a', 'c', '6x', '6X', '7x', 'fx', 'FX', 'Fx', 'SIR', 'sir', 'Sir', 'SI', 'si', 'S', 's', 'gs', 'fs', 'h', 'GS', 'FS', 'H', ' 6 ', ' 6X ', '6 ',
  ' A', 'A ', '6XX', 'XX', 'X', 'x', 'AX', 'ax', 'SX', 'sx', 'SIX', 'six', 'SIRX', 'sirx', 'GSX', 'HX', 'hx', 'SS', 'ss', '66', '6 X', '6-X', '6X ', '\t6\n',
  '8', '9', '0', '10', 'T', 't', 'V', 'K', 'k', '\u212a', 'ß', 'ſ', 'ſi', 'ſir', 'İ', 'ı', 'ﬁ', 'Ａ', 'а', 'A\u0301', 'A train', 'the A', 'line A', '6 train',
  'shuttle', 'S shuttle', '42 St Shuttle', 'Franklin', 'Rockaway', 'SIR ', 'staten island', 'express', '6 express', '<6>', '(6)', '[6]', '6/6X', 'N/Q/R/W',
  'null', 'undefined', 'constructor', '__proto__', 'toString', '😀', '\u00a06\u00a0', '\ufeffA', 'A\ufeff', '６', '6\u200b'];
const lineList = [...new Set([...routeIds, ...routeIds.map(id => id.toLowerCase()), ...oddLines])];
const bits = list => list.map(v => (v ? '1' : '0')).join('');
const stationList = Object.values(stationInfos).filter(Boolean);
const lines = {
  ids: lineList,
  // riderLine(id) → [line, express]
  riderLine: lineList.map(id => { const r = info.riderLine(id); return [r.line, r.express]; }),
  // routeMatchesLine(route, line): row per route, one character per line
  routeMatchesLine: lineList.map(route => bits(lineList.map(line => info.routeMatchesLine(route, line)))),
  routeMatchesLineUndefined: bits(lineList.map(line => info.routeMatchesLine(undefined, line))),
  // stationServesLine(station, line): row per station (parents in stops.txt order), one character per line
  stationIds: stationList.map(s => s.stopId),
  stationServesLine: stationList.map(station => bits(lineList.map(line => info.stationServesLine(station, line)))),
  sortRoutes: [],
  riderLines: []
};
const sortInputs = [
  routeIds, lineList, [...routeIds].reverse(), [], [''], ['', ''], ['S', 'SIR', '7', '1', 'A'], ['SIR', 'S'], ['10', '9', '2', '1', 'A', 'a', 'B', 'b'],
  ['a', 'A'], ['A', 'a'], ['6X', '6', '6x'], ['6', '06', '006'], ['006', '06', '6'], ['7X', '7', 'FX', 'F'], ['1', '2', '3', '7', 'A', 'C', 'E', 'N', 'Q', 'R', 'W', 'S'],
  ['Z', 'J', 'M', 'L', 'G', 'F', 'D', 'B', '7', '6', '5', '4'], ['SIR', '1', 'S', 'A', '7'], ['GS', 'FS', 'H', 'SI'], ['s', 'S', 'sir', 'SIR', 'Sir'],
  ['B', 'b', 'A', 'a', '2', '1', '10', '01', '1'], ['A1', 'A10', 'A2', 'A02', 'a1', 'a10'], ['1A', '1a', '10A', '2A', '01A'], [' A', 'A', 'A ', ' a'],
  ['-', '_', '.', ' ', '', '0', 'a'], ['é', 'e', 'f', 'z', 'E'], ['N', 'Q', 'R', 'W', 'N', 'Q'], ['W', 'R', 'Q', 'N']
];
for (let i = 0; i < 400; i++) sortInputs.push(shuffle(routeIds).slice(0, 1 + int(routeIds.length)));
for (let i = 0; i < 400; i++) sortInputs.push(shuffle(lineList).slice(0, 1 + int(14)));
for (let i = 0; i < 300; i++) sortInputs.push(shuffle(['1', '2', '3', '4', '5', '6', '7', 'A', 'B', 'C', 'D', 'E', 'F', 'G', 'J', 'L', 'M', 'N', 'Q', 'R', 'S', 'W', 'Z', 'SIR']).slice(0, 2 + int(12)));
for (let i = 0; i < 200; i++) {
  const list = [];
  const n = 2 + int(10);
  for (let j = 0; j < n; j++) list.push(pick(['1', '01', '2', '10', '9', 'A', 'a', 'B', 'b', 'AB', 'Ab', 'aB', 'ab', 'A1', 'A01', 'a1', 'S', 'SIR', 'SI', 's', '', ' ', '-', '6X', '6x', '6']));
  sortInputs.push(list);
}
lines.sortRoutes = sortInputs.map(list => [list, info.sortRoutes(list)]);
const riderInputs = [routeIds, lineList, [], ['6X', 'FS', '6', 'GS', 'SI', '2'], ['6X', 'FS'], ['gs', 'fs', 'h', 'si'], ['A', 'a', ' a '], ['7X', '7', '6X', '6', 'FX', 'F']];
for (let i = 0; i < 400; i++) riderInputs.push(shuffle(lineList).slice(0, 1 + int(12)));
for (let i = 0; i < 200; i++) riderInputs.push(shuffle(routeIds).slice(0, 1 + int(10)));
lines.riderLines = riderInputs.map(list => [list, info.riderLines(list)]);
write('lines.json', lines, lineList.length * (1 + lineList.length + 1) + stationList.length * lineList.length + lines.sortRoutes.length + lines.riderLines.length);

// ====================================================================== collate.json
// a.localeCompare(b, 'en', { numeric: true }) for pairs of ASCII strings, as sortRoutes uses it
const compare = (a, b) => Math.sign(a.localeCompare(b, 'en', { numeric: true }));
const routeAlphabet = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz';
const asciiAll = Array.from({ length: 128 }, (_, i) => String.fromCharCode(i)).join('');
const numberish = '0011223456789Aa -.';
const word = (chars, max) => {
  let s = '';
  const n = int(max + 1);
  for (let i = 0; i < n; i++) s += chars[int(chars.length)];
  return s;
};
const pairs = [];
const pair = (a, b) => pairs.push([a, b, compare(a, b)]);
for (const a of lineList) for (const b of lineList) if (/^[\x00-\x7f]*$/.test(a + b)) pair(a, b);
for (let i = 0; i < 128; i++) for (let j = 0; j < 128; j++) pair(asciiAll[i], asciiAll[j]);
for (let i = 0; i < 128; i++) { pair(asciiAll[i] + 'b', 'a'); pair('a' + asciiAll[i] + 'b', 'ab'); pair(asciiAll[i], ''); pair('1' + asciiAll[i] + '2', '12'); }
for (let i = 0; i < 6000; i++) pair(word(routeAlphabet, 4), word(routeAlphabet, 4));
for (let i = 0; i < 6000; i++) pair(word(asciiAll, 6), word(asciiAll, 6));
for (let i = 0; i < 6000; i++) pair(word(numberish, 8), word(numberish, 8));
for (let i = 0; i < 3000; i++) { const a = word(routeAlphabet, 5); pair(a, shuffle([...a]).join('')); }
for (let i = 0; i < 3000; i++) { const a = word(routeAlphabet, 6); pair(a, a.replace(/[a-z]/i, c => (random() < 0.5 ? c.toUpperCase() : c.toLowerCase()))); }
for (let i = 0; i < 2000; i++) { const a = word('0123456789', 12); pair(a, '0'.repeat(int(4)) + a.slice(int(3))); }
// Long numbers: ICU compares at most 254 digits as one number
for (const n of [20, 100, 253, 254, 255, 256, 300, 507, 508, 509, 600]) {
  for (let i = 0; i < 6; i++) {
    const a = String(1 + int(9)) + word('0123456789', n).padEnd(n - 1, '0').slice(0, n - 1);
    const at = int(n);
    const b = a.slice(0, at) + String(int(10)) + a.slice(at + 1);
    pair(a, b);
    pair(a, a.slice(0, -1));
    pair('0'.repeat(int(3)) + a, b + 'A');
    pair(a + 'a', a + 'A');
    pair(a, '9'.repeat(n - 1));
    pair('1' + '0'.repeat(n), '9'.repeat(n));
  }
}
write('collate.json', { pairs }, pairs.length);

// ====================================================================== distance.json
const num = x => (Number.isFinite(x) ? x : String(x));
const distances = [];
const dist = (a, b, c, d) => distances.push([a, b, c, d].map(num).concat(num(calculateDistance(a, b, c, d))));
const coords = parents.map(s => [Number(s.stop_lat), Number(s.stop_lon)]);
for (let i = 0; i < 2000; i++) { const p = pick(coords), q = pick(coords); dist(p[0], p[1], q[0], q[1]); }
for (let i = 0; i < 3000; i++) { const q = pick(coords); dist(40.5 + random() * 0.45, -74.26 + random() * 0.56, q[0], q[1]); }
for (let i = 0; i < 1000; i++) { const q = pick(coords); dist(q[0] + (random() - 0.5) * 0.002, q[1] + (random() - 0.5) * 0.002, q[0], q[1]); }
for (let i = 0; i < 1000; i++) dist(random() * 180 - 90, random() * 360 - 180, random() * 180 - 90, random() * 360 - 180);
for (const [a, b, c, d] of [[0, 0, 0, 0], [40.7557, -73.987, 40.7557, -73.987], [90, 0, -90, 0], [0, 0, 0, 180], [0, -180, 0, 180], [90, 0, 90, 180],
  [0, 0, 0, 1e-9], [0, 0, 1e-9, 0], [40.75, -73.98, 40.75 + 1e-12, -73.98], [89.999999, 0, 89.999999, 180], [0, 179.999999, 0, -179.999999],
  [45, 45, -45, -135], [1e6, 1e6, -1e6, -1e6], [1e300, 0, 0, 0], [NaN, 0, 0, 0], [0, 0, 0, NaN], [Infinity, 0, 0, 0], [0, 0, -Infinity, 0],
  [40.7128, -74.006, 51.5074, -0.1278], [40.7128, -74.006, -33.8688, 151.2093], [-0, 0, 0, -0], [5e-324, 0, 0, 0], [91, 181, -91, -181]]) dist(a, b, c, d);
write('distance.json', { distances }, distances.length);

// ====================================================================== csv.json
const csvCases = [
  '', ' ', '\n', 'a', 'a,b', 'a,b\n', 'a,b\n1,2', 'a,b\n1,2\n', 'a,b\n1,2\n3,4', 'a,b\r\n1,2\r\n3,4\r\n', 'a,b\r1,2\r3,4', '\ufeffa,b\n1,2', '\ufeff\ufeffa,b\n1,2',
  'a,b\n\n1,2', 'a,b\n1,2\n\n\n3,4\n\n', 'a,b\n \n1,2', 'a,b\n,\n1,2', 'a,b\n1', 'a,b\n1,2,3', 'a,b,c\n1,2', 'a,b,c\n,,', 'a,b,c\n,2,', 'a,b\n1,2,',
  'a,b\n"1,2",3', 'a,b\n"1,2,3', 'a,b\n1,"2', 'a,b\n"1""2",3', 'a,b\n"""",""', 'a,b\n"",x', 'a,b\n" 1 "," 2 "', 'a,b\n 1 , 2 ', 'a,b\n"1"x,2', 'a,b\nx"1",2',
  'a,b\n1"2"3,4', 'a,b\n1""2,3', 'a,b\n"1"2",3', 'a,b\n"line\nbreak",2', 'a,b\n"a,""b"",c",d', '"a","b"\n1,2', '"a,b",c\n1,2', ' a , b \n1,2', 'a,a\n1,2',
  'a,b,a\n1,2,3', ',b\n1,2', 'a,\n1,2', ',\n1,2', ',,\n1,2,3', 'a\n1', 'a\n1\n2', 'a\n\n', 'a\n ', '__proto__,b\n1,2', 'a,__proto__\n1,2', 'constructor,toString\n1,2',
  '1,0,2\nx,y,z', '10,2,1,b,a\nv,w,x,y,z', 'a,b\n0,false', 'a,b\n1,2\r', 'a,b\n1,2\r\n', 'a,b\r\n"1",2\r\n', 'a,b\r\n1,"2"\r\n', 'a,b\n\t1\t,\t2\t',
  'a,b\n\u00a01\u00a0,\u30002\u3000', 'a,b\n\ufeff1,2\ufeff', 'a b,c d\n1 2,3 4', 'a;b\n1;2', 'a\tb\n1\t2', 'a,b\n1,2\n3', 'a,b\n1,2\n3,4,5,6', 'a,b\n"', 'a,b\n""', 'a,b\n"""',
  'a,b\n,"', 'a,b\n",",', 'é,ü\nñ,ø', '名前,番号\n東京,１', '😀,b\n😀😀,"😀,😀"', 'a,b\n1,2\n \n', '   a,b\n1,2   ', '\n\na,b\n1,2\n\n', 'a,b\n1,2\n\ufeff',
  'stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\n101,Van Cortlandt Park-242 St,40.889248,-73.898583,1,\n101N,Van Cortlandt Park-242 St,40.889248,-73.898583,,101\n',
  'route_id,route_desc\nA,"Trains operate between Inwood-207 St, Manhattan and Far Rockaway-Mott Av, Queens at all times. Also, ""special"" trains."\n'
];
const csvRows = csvCases.map(content => [content, parseCSV(content)]);
const realFiles = ['stops.txt', 'transfers.txt', 'routes.txt'].map(file => {
  const content = fs.readFileSync(path.join(testdata, 'gtfs', file), 'utf-8');
  const rows = parseCSV(content);
  return { file, rows: rows.length, sha256: sha256(JSON.stringify(rows)), first: rows[0], last: rows[rows.length - 1] };
});
// The same files with Windows line endings and a byte order mark parse to the same rows
const crlf = ['stops.txt', 'transfers.txt', 'routes.txt'].map(file => {
  const content = '\ufeff' + fs.readFileSync(path.join(testdata, 'gtfs', file), 'utf-8').replace(/\n/g, '\r\n');
  return { file, sha256: sha256(JSON.stringify(parseCSV(content))) };
});
write('csv.json', { cases: csvRows, realFiles, crlf }, csvRows.length + 6);

// ====================================================================== js.json
// The JavaScript built-ins the port re-implements: case conversion, Number(), parseInt(), UTF-8 decoding, JSON
const lower = [], upper = [];
for (let cp = 0; cp <= 0x10FFFF; cp++) {
  if (cp >= 0xD800 && cp <= 0xDFFF) continue;
  const s = String.fromCodePoint(cp);
  const l = s.toLowerCase(), u = s.toUpperCase();
  if (l !== s) lower.push([cp, l]);
  if (u !== s) upper.push([cp, u]);
}
// Final sigma: how each code point behaves after and before a capital sigma.
// 'c' cased (not ignorable), 'i' case-ignorable, 'n' neither — in runs [first code point, class]
const sigmaClass = cp => {
  const ch = String.fromCodePoint(cp);
  const end = ('a\u03a3' + ch).toLowerCase()[1] === '\u03c2';      // final when ch is ignorable or uncased
  const mid = ('a\u03a3' + ch + 'b').toLowerCase()[1] === '\u03c2'; // final when ch is uncased and not ignorable
  return !end ? 'c' : mid ? 'n' : 'i';
};
const sigmaRuns = [];
for (let cp = 0; cp <= 0x10FFFF; cp++) {
  if (cp >= 0xD800 && cp <= 0xDFFF) continue;
  const cls = sigmaClass(cp);
  if (sigmaRuns.length === 0 || sigmaRuns[sigmaRuns.length - 1][1] !== cls) sigmaRuns.push([cp, cls]);
}
const caseStrings = ['', 'abc', 'ABC', 'Times Sq-42 St', 'İstanbul', 'ISTANBUL', 'ıi', 'ΟΔΟΣ', 'ΟΔΟΣ ΟΔΟΣ', 'ΑΣ', 'ΑΣ.', 'ΑΣ Β', 'Σ', 'ΣΣ', 'ΣΣΣ', 'ΑΣΑ', 'Α.Σ', "Α'Σ",
  "ΑΣ'", "ΑΣ'Α", 'ΑΣ\u0301', 'ΑΣ\u0301Α', 'Α\u0301Σ', 'aΣ', 'aΣb', '1Σ', 'Σ1', 'aΣ1', ' Σ', 'Σ ', 'a Σ', 'aΣ b', 'A\u00adΣ', 'A\u200dΣ\u200d', 'AΣ:', 'AΣ·B', 'ǅΣ',
  'ʰΣ', 'AʰΣ', 'AΣʰ', 'AΣʰB', 'ⅰΣ', 'ⒶΣ', 'AΣⒶ', '🄰Σ', 'ΌΣΟΣ', 'ὈΔΥΣΣΕΎΣ', 'ß', 'ẞ', 'straße', 'ﬁ', 'ﬃ', 'ŉ', 'ǰ', 'ΐ', 'ῷ', 'ᾳ', 'ᾼ', 'և', 'ﬓ', 'ǆ', 'ǅ', 'Ǆ',
  'i\u0307', 'I\u0307', 'İ\u0307', 'K', 'Å', 'Ω', 'ſ', 'ς', 'σ', 'µ', 'ÿ', 'Ÿ', 'ɐ', 'Ɐ', 'ꞵ', 'Ꞵ', '𐐀', '𐐨', '𞤀', '𞤢', 'ⓐ', 'Ⓐ', 'ａ', 'Ａ', '１', 'ǈ', 'ǉ', 'Ǉ',
  'Hello, World!', 'ΧΑΟΣ', 'χάος', 'ΧΑΟΣ!', 'Σ\u0345', 'Α\u0345Σ', 'ΑΣ\u0345', 'aΣ\u0345b', '\ud83d\ude00Σ', 'Σ\ud83d\ude00', 'a\ud83d\ude00Σ'];
for (let i = 0; i < 400; i++) caseStrings.push(word(['Σ', 'Σ', 'α', 'Α', 'a', 'B', ' ', '.', "'", '\u0301', '1', '-', ':', 'ʰ', '\u00ad', 'ß', 'İ', 'ﬁ'], 7));

const numberStrings = ['', ' ', '0', '-0', '+0', '1', '-1', '+1', '1.5', '.5', '5.', '-.5', '+.5', '.', '-.', '1e3', '1E3', '1e+3', '1e-3', '1e', '1e+', 'e3', '1.e3', '.e3',
  '1.5e3', '1..5', '1.5.5', '0x10', '0X1f', '0xg', '0x', '-0x10', '+0x10', '0o17', '0O17', '0o8', '0o', '0b11', '0B11', '0b2', '0b', '017', '08', '00', '1_000', '1,000', '1 000',
  ' 12 ', '\t12\n', '\u00a012\u00a0', '\ufeff12', '12\u3000', '\u200b12', '12abc', 'abc', 'NaN', 'nan', 'Infinity', '-Infinity', '+Infinity', 'infinity', 'INFINITY', 'Inf', 'inf',
  '-inf', 'Infinityx', ' Infinity ', '1e400', '-1e400', '1e-400', '4e-324', '5e-324', '2.5e-324', '1.7976931348623157e308', '1.7976931348623159e308', '9007199254740993',
  '9007199254740992', '0.1', '0.30000000000000004', '40.754672', '-73.986754', '40.754672 ', '40,754672', '40.754672N', '१२', '１２', '0x1p3', '0x1.8', '1f', '1d', '1n', '1L',
  '0xFFFFFFFFFFFFFFFFFF', '0xfffffffffffff800', '0x20000000000001', '0x20000000000003', '0b' + '1'.repeat(70), '0o' + '7'.repeat(30), '1'.repeat(400), '0.' + '0'.repeat(400) + '1',
  '0'.repeat(50) + '1', '-', '+', '--1', '+-1', '1-', '1+1', '1e1e1', '1e1.5', 'true', 'false', 'null', 'undefined', '[]', '{}', '"1"', "'1'", '1\n2', '1\u0000', '\u00001',
  '00.5', '0.0', '0e0', '0e', '.0', '0.', '-0.0', '+.0e-0', '1e+0', '1e-0', '1E+10', '1e10', '123456789012345678901234567890', '0.000001', '0.0000001', '1e21', '1e-7'];
const parseIntStrings = [...numberStrings, '1798132517460', ' 1798132517460\n', '1798132517460abc', '17981.9', '-17981', '+17981', '- 1', '0x1F', '0X1f', '-0x1f', '+0X1F', '0xg1',
  '0x', '0x-1', '1e3', '12px', 'px12', '  42', '42  ', '4 2', '١٢', '0b11', '0o17', '9'.repeat(25), '9'.repeat(400), '0x' + 'f'.repeat(20), '0x' + 'f'.repeat(300),
  '0xfffffffffffff800', '0x20000000000001', '0x20000000000003', '9007199254740993', '18014398509481985', '00012', '-00012', '0', '-0', '\u00a012', '\ufeff12', '\u200b12', '1\u00a02'];

const utf8Inputs = [[], [0x41], [0xEF, 0xBB, 0xBF, 0x41], [0x80], [0xBF], [0xC0, 0x80], [0xC1, 0xBF], [0xC2], [0xC2, 0x41], [0xC2, 0xA9], [0xE0, 0x80, 0x80], [0xE0, 0x9F, 0xBF],
  [0xE0, 0xA0, 0x80], [0xE2, 0x82], [0xE2, 0x82, 0x41], [0xE2, 0x82, 0xAC], [0xE2, 0x41, 0x82], [0xED, 0x9F, 0xBF], [0xED, 0xA0, 0x80], [0xED, 0xBF, 0xBF], [0xEE, 0x80, 0x80],
  [0xF0, 0x80, 0x80, 0x80], [0xF0, 0x8F, 0xBF, 0xBF], [0xF0, 0x90, 0x80, 0x80], [0xF0, 0x9F, 0x98, 0x80], [0xF0, 0x9F, 0x98], [0xF0, 0x9F], [0xF0], [0xF0, 0x9F, 0x98, 0x41],
  [0xF0, 0x9F, 0x41, 0x80], [0xF4, 0x8F, 0xBF, 0xBF], [0xF4, 0x90, 0x80, 0x80], [0xF5, 0x80, 0x80, 0x80], [0xF8, 0x88, 0x80, 0x80, 0x80], [0xFE], [0xFF], [0xFF, 0xFE, 0x41, 0x00],
  [0x41, 0x80, 0x42], [0x41, 0xC2, 0x42], [0x41, 0xE2, 0x82, 0x42], [0xE2, 0x82, 0xE2, 0x82, 0xAC], [0xF0, 0x9F, 0x98, 0xF0, 0x9F, 0x98, 0x80], [0xC2, 0xC2, 0xA9],
  [0xE0, 0xE0, 0xA0, 0x80], [0xED, 0xED, 0x9F, 0xBF], [0xF0, 0xF0, 0x90, 0x80, 0x80], [0xF4, 0xF4, 0x8F, 0xBF, 0xBF], [0x00], [0x41, 0x00, 0x42], [0x7F]];
const byteChoices = [0x00, 0x41, 0x7F, 0x80, 0x8F, 0x90, 0x9F, 0xA0, 0xBF, 0xC0, 0xC1, 0xC2, 0xDF, 0xE0, 0xE1, 0xEC, 0xED, 0xEE, 0xEF, 0xF0, 0xF1, 0xF3, 0xF4, 0xF5, 0xF8, 0xFF];
for (let i = 0; i < 3000; i++) {
  const bytes = [];
  const n = 1 + int(8);
  for (let j = 0; j < n; j++) bytes.push(random() < 0.7 ? pick(byteChoices) : int(256));
  utf8Inputs.push(bytes);
}
const jsonTexts = ['null', 'true', 'false', '0', '-0', '1', '-1', '1.0', '1.50', '1e2', '1E2', '1e+2', '1e-2', '0.1', '1e400', '-1e400', '1e-400', '123456789012345678901234567890',
  '9007199254740993', '0.30000000000000004', '1e21', '1e-7', '0.000001', '""', '"a"', '"\\u0041"', '"\\n\\t\\"\\\\\\/"', '"\\u2028\\u2029"', '"\u2028"', '"\\u0000\\u001f\\u007f"',
  '"é😀"', '"\\ud83d\\ude00"', '"<>&"', '[]', '[1,2,3]', '[1, 2 ,3 ]', '[[],[[]]]', '{}', '{"a":1}', '{"b":1,"a":2}', '{"2":1,"1":2,"a":3,"0":4}', '{"a":1,"a":2}',
  '{"a":1,"b":2,"a":3}', '{"__proto__":1,"a":2}', '{"":1}', '{"a":{"b":{"c":[1,{"d":null}]}}}', ' {"a" : 1 } ', '\n[\n1\n]\n', '\t1\t', '{"10":1,"9":2,"-1":3,"1.5":4,"01":5,"4294967295":6,"4294967294":7}',
  '', ' ', 'nul', 'NULL', 'undefined', 'NaN', 'Infinity', '+1', '01', '1.', '.5', '1e', '-', '--1', '0x10', "'a'", '"a', 'a"', '"\\x41"', '"\\u12"', '"\t"', '"\n"', '[1,]', '[,1]', '[1 2]',
  '{a:1}', "{'a':1}", '{"a":1,}', '{"a"}', '{"a":}', '{,}', '[', ']', '{', '}', '[}', '{]', '1 2', 'null null', '{"a":1}{"b":2}', '[1]x', '\ufeff1', '1\ufeff', '\u00a01', '// c\n1', '/* c */1',
  '{"fetchedAt":1798132517460,"rows":[{"gtfs_stop_id":"R01","complex_id":"1","georeference":{"type":"Point","coordinates":[-73.912034,40.775036]},":@computed_region_yamh_8v7k":"196"}]}'];

write('js.json', {
  unicode: process.versions.unicode,
  lower, upper, sigmaRuns,
  caseStrings: caseStrings.map(s => [s, s.toLowerCase(), s.toUpperCase()]),
  // Number(text) and parseInt(text), written as text so that NaN, Infinity and -0 survive JSON
  numbers: numberStrings.map(s => [s, Object.is(Number(s), -0) ? '-0' : String(Number(s))]),
  parseInts: parseIntStrings.map(s => [s, Object.is(parseInt(s), -0) ? '-0' : String(parseInt(s))]),
  // Buffer.from(bytes).toString('utf8'), bytes as hex
  utf8: utf8Inputs.map(bytes => [Buffer.from(bytes).toString('hex'), Buffer.from(bytes).toString('utf8')]),
  // JSON.stringify(JSON.parse(text)), or the error
  json: jsonTexts.map(text => [text, outcome(() => JSON.stringify(JSON.parse(text)))])
}, lower.length + upper.length + sigmaRuns.length + caseStrings.length + numberStrings.length + parseIntStrings.length + utf8Inputs.length + jsonTexts.length);

// ====================================================================== setstations.json
// setStations(rows) for rows as the dataset writes them and for the gaps a dataset can have:
// missing or null text, "NaN", numbers that are not numbers. (Runs last: it replaces the station list.)
const base = { gtfs_stop_id: 'R16', complex_id: '611', stop_name: 'Times Sq-42 St', borough: 'M', daytime_routes: 'N Q R W',
  north_direction_label: 'Uptown', south_direction_label: 'Downtown', ada: '1', ada_notes: 'NaN', gtfs_latitude: '40.754672', gtfs_longitude: '-73.986754' };
const without = (row, ...keys) => Object.fromEntries(Object.entries(row).filter(([k]) => !keys.includes(k)));
const rowSets = [
  [base],
  [],
  [base, { ...base, gtfs_stop_id: '127', daytime_routes: '1 2 3' }, { ...base, gtfs_stop_id: '725', daytime_routes: '7', complex_id: '611' }, { ...base, gtfs_stop_id: 'A27', complex_id: '612' }],
  // rows without a stop ID are skipped
  [{ ...base, gtfs_stop_id: '' }, { ...base, gtfs_stop_id: null }, without(base, 'gtfs_stop_id'), { ...base, gtfs_stop_id: 0 }, { ...base, gtfs_stop_id: false }, { ...base, gtfs_stop_id: 'A27' }],
  // the same stop twice: the last row is found by ID, both are in the complex
  [base, { ...base, stop_name: 'Second row', daytime_routes: 'S' }],
  [base, { ...base, complex_id: '999', stop_name: 'Second row' }],
  // values that are not rows
  [1, 'R16', true, [], [base], {}, base],
  [null], [base, null], [undefined], 
  // direction labels
  ...['NaN', '', ' ', '\t', '\u00a0', null, undefined, 'Last Stop', ' Uptown ', 'nan', 'NAN', 'NaN ', 5, true, ['Uptown'], { a: 1 }].flatMap(v => [
    [{ ...base, north_direction_label: v }], [{ ...base, south_direction_label: v }], [{ ...base, north_direction_label: v, south_direction_label: v }]]),
  [without(base, 'north_direction_label', 'south_direction_label')],
  [{ ...base, north_direction_label: 'Last Stop', south_direction_label: 'Last Stop' }],
  [{ ...base, north_direction_label: 'Last Stop' }], [{ ...base, south_direction_label: 'Last Stop' }],
  // ADA notes
  ...['NaN', '', '  ', null, undefined, 'Elevator at the NE corner', ' padded ', 0, 7, false, ['x'], {}].map(v => [{ ...base, ada_notes: v }]),
  [without(base, 'ada_notes')],
  // daytime routes
  ...['N Q R W', '', ' ', 'N  Q', ' N Q ', 'S', 'SIR', 'n q', 'N\tQ', 'N,Q', 'N\u00a0Q', 'NQRW', '1 2 3 7 A C E N Q R W S', null, undefined, 5, 0, true, false, ['N', 'Q'], [], {}]
    .map(v => [{ ...base, daytime_routes: v }]),
  [without(base, 'daytime_routes')],
  // ADA level
  ...['0', '1', '2', '3', '', ' ', ' 1', '1 ', '01', '1.0', 'full', 'none', 'true', 'null', 'undefined', null, undefined, 0, 1, 2, 3, 1.5, -1, true, false, ['1'], [1], [2], ['1', '2'], [], {}]
    .map(v => [{ ...base, ada: v }]),
  [without(base, 'ada')],
  // coordinates
  ...['40.75', '', ' ', ' 40.75 ', '\n40.75\t', 'abc', '40.75abc', '40,75', '1e2', '0x10', '0b11', '0o17', 'Infinity', '-Infinity', '-0', '+5', '.5', '5.', 'NaN', '1_0',
    null, undefined, 40.75, -73.986754, 0, -0, 1e21, 1e-7, true, false, [], ['5'], [5], [1, 2], [[7]], [null], {}, { a: 1 }]
    .flatMap(v => [[{ ...base, gtfs_latitude: v }], [{ ...base, gtfs_longitude: v }]]),
  [without(base, 'gtfs_latitude', 'gtfs_longitude')],
  // text as the dataset has it, with characters that JSON escapes
  [{ ...base, stop_name: 'Name "quoted" <b> & \\ / \u2028 é 😀', borough: 'Bk', ada_notes: 'line\nbreak\ttab' }],
  [{ ...base, stop_name: '', borough: '' }],
  // extra keys are ignored
  [{ ...base, station_id: '1', division: 'BMT', georeference: { type: 'Point', coordinates: [-73.9, 40.7] }, ':@computed_region': '196', 10: 'x', constructor: 'c' }],
  // many stations, shuffled complexes
  fixtureRowsForSetStations()
];
function fixtureRowsForSetStations() {
  return JSON.parse(fs.readFileSync(path.join(testdata, 'fixtures/stations.json'), 'utf-8'));
}
const probeIds = ['R16', 'R16N', 'R16S', '127', '725', 'A27', '635', 'D43', '726', 'N', 'S', '', 'undefined', 'null', '0', 'false'];
const setStationsCases = rowSets.map(rows => {
  // undefined cannot be written as JSON: such a property is left out, such a row becomes null
  const text = JSON.stringify(rows);
  const parsed = JSON.parse(text);
  info.setStations([]);
  const result = outcome(() => {
    info.setStations(parsed);
    return probeIds.map(id => [
      info.getStationInfo(id) ?? null,
      info.getComplexStations(id).map(st => `${st.stopId}/${st.name}`),
      info.getComplexRoutes(id),
      info.directionLabel(id)
    ]);
  });
  return [text, result];
});
write('setstations.json', { probes: probeIds, cases: setStationsCases }, setStationsCases.length);

if (fetchCalls !== 0) throw new Error(`fetch was called ${fetchCalls} times`);
console.log(`Node ${process.version}, ICU ${process.versions.icu}, Unicode ${process.versions.unicode}`);
for (const [name, size] of Object.entries(sizes)) console.log(`${name}: ${size}`);
console.log(`${matching.length} queries, ${directionList.length} directions x ${samplePlatforms.length} platforms`);
