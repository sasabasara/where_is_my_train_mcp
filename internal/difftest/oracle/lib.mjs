// Shared helpers for the differential-test oracle scripts (record, derive, gencalls, run, stats).
// Node only, no dependencies beyond what the TypeScript server already has in node_modules.
import fs from 'node:fs';
import fsp from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import zlib from 'node:zlib';
import crypto from 'node:crypto';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';

export const ORACLE_DIR = path.dirname(fileURLToPath(import.meta.url));
export const DIFFTEST_DIR = path.dirname(ORACLE_DIR);
export const REPO = path.resolve(DIFFTEST_DIR, '../..');
export const TESTDATA = path.join(DIFFTEST_DIR, 'testdata');
export const CORPUS_ROOT = path.join(TESTDATA, 'corpus');
export const SCRIPTS_DIR = path.join(TESTDATA, 'scripts');
export const EXPECTED_DIR = path.join(TESTDATA, 'expected');

/** Modules from the repository's node_modules (this directory has no package.json of its own). */
export const repoRequire = createRequire(path.join(REPO, 'package.json'));

const MTA = 'https://api-endpoint.mta.info/Dataservice/mtagtfsfeeds/';

/** The eight GTFS-realtime feeds, keyed as in src/services/mtaService.ts (MTA_FEEDS). */
export const FEEDS = {
  nqrw: `${MTA}nyct%2Fgtfs-nqrw`,
  '1234567s': `${MTA}nyct%2Fgtfs`,
  g: `${MTA}nyct%2Fgtfs-g`,
  ace: `${MTA}nyct%2Fgtfs-ace`,
  bdfm: `${MTA}nyct%2Fgtfs-bdfm`,
  jz: `${MTA}nyct%2Fgtfs-jz`,
  l: `${MTA}nyct%2Fgtfs-l`,
  si: `${MTA}nyct%2Fgtfs-si`
};

/**
 * Everything the server reads from upstream. `key` is a short name used on the command line of
 * derive.mjs; `file` is the name inside a corpus directory; `static` marks data that changes rarely.
 */
export const UPSTREAM = [
  ...Object.entries(FEEDS).map(([name, url]) => ({
    key: `feed:${name}`, url, file: `${url.split('%2F').pop()}.pb.gz`, encoding: 'gzip', kind: 'feed', feed: name
  })),
  { key: 'alerts', url: `${MTA}camsys%2Fsubway-alerts.json`, file: 'subway-alerts.json.gz', encoding: 'gzip', kind: 'json' },
  { key: 'outages', url: `${MTA}nyct%2Fnyct_ene.json`, file: 'nyct_ene.json.gz', encoding: 'gzip', kind: 'json' },
  { key: 'equipment', url: `${MTA}nyct%2Fnyct_ene_equipments.json`, file: 'nyct_ene_equipments.json.gz', encoding: 'gzip', kind: 'json' },
  { key: 'stations', url: 'https://data.ny.gov/resource/39hk-dx4f.json?$limit=5000', file: 'stations.json.gz', encoding: 'gzip', kind: 'json', static: true },
  { key: 'gtfs', url: 'https://rrgtfsfeeds.s3.amazonaws.com/gtfs_subway.zip', file: 'gtfs_subway.min.zip', encoding: 'identity', kind: 'zip', static: true }
];

export const GTFS_FILES = ['stops.txt', 'transfers.txt', 'routes.txt'];

export const urlOfKey = key => {
  const entry = UPSTREAM.find(u => u.key === key);
  if (!entry) throw new Error(`unknown upstream key "${key}" (known: ${UPSTREAM.map(u => u.key).join(', ')})`);
  return entry.url;
};

export const sha256 = buf => crypto.createHash('sha256').update(buf).digest('hex');

// ---------------------------------------------------------------------------------------------
// JSON lines, optionally gzipped (by file name)

export function readJsonl(file) {
  let buf = fs.readFileSync(file);
  if (file.endsWith('.gz')) buf = zlib.gunzipSync(buf);
  return buf.toString('utf8').split('\n').filter(line => line.trim() !== '').map((line, i) => {
    try {
      return JSON.parse(line);
    } catch (error) {
      throw new Error(`${file}: line ${i + 1} is not JSON: ${error.message}`);
    }
  });
}

export function writeJsonl(file, rows) {
  fs.mkdirSync(path.dirname(file), { recursive: true });
  let buf = Buffer.from(rows.map(row => JSON.stringify(row)).join('\n') + '\n', 'utf8');
  if (file.endsWith('.gz')) buf = zlib.gzipSync(buf, { level: 9 });
  fs.writeFileSync(file, buf);
  return buf.length;
}

// ---------------------------------------------------------------------------------------------
// Corpus: one directory with meta.json and the recorded response bodies

/**
 * Load a corpus by name (a directory under testdata/corpus) or by path.
 * get(url) returns { status, statusText, contentType, body } or undefined for a URL that was not recorded.
 */
export function loadCorpus(nameOrDir) {
  const dir = fs.existsSync(path.join(nameOrDir, 'meta.json')) ? path.resolve(nameOrDir) : path.join(CORPUS_ROOT, nameOrDir);
  const meta = JSON.parse(fs.readFileSync(path.join(dir, 'meta.json'), 'utf8'));
  const bodies = new Map();
  const get = url => {
    const response = meta.responses[url];
    if (!response) return undefined;
    if (!bodies.has(url)) {
      let body = fs.readFileSync(path.join(dir, response.file));
      if (response.encoding === 'gzip') body = zlib.gunzipSync(body);
      bodies.set(url, body);
    }
    return { status: response.status, statusText: response.statusText ?? '', contentType: response.contentType ?? null, body: bodies.get(url) };
  };
  return { name: meta.name, dir, meta, capturedAt: meta.capturedAt, get, body: key => get(urlOfKey(key))?.body };
}

// ---------------------------------------------------------------------------------------------
// GTFS-realtime decoding with the server's own schema files

let rootPromise = null;
export function gtfsRoot() {
  const protobuf = repoRequire('protobufjs');
  rootPromise ??= protobuf.load([
    path.join(REPO, 'src/schemas/gtfs-realtime.proto'),
    path.join(REPO, 'src/schemas/nyct-subway.proto')
  ]);
  return rootPromise;
}

/** Decode a feed the way the server does (fetchSingleFeed in mtaService.ts). */
export async function decodeFeed(buf) {
  const FeedMessage = (await gtfsRoot()).lookupType('transit_realtime.FeedMessage');
  return FeedMessage.toObject(FeedMessage.decode(buf), { longs: String, enums: String, bytes: String, arrays: true });
}

export function feedSummary(decoded) {
  const routes = {};
  let tripUpdates = 0, vehicles = 0, alerts = 0;
  for (const entity of decoded.entity) {
    if (entity.tripUpdate) {
      tripUpdates++;
      const route = entity.tripUpdate.trip?.routeId ?? '';
      routes[route] = (routes[route] ?? 0) + 1;
    }
    if (entity.vehicle) vehicles++;
    if (entity.alert) alerts++;
  }
  return {
    headerTimestamp: Number(decoded.header?.timestamp),
    entities: decoded.entity.length, tripUpdates, vehicles, alerts,
    tripUpdatesByRoute: Object.fromEntries(Object.entries(routes).sort(([a], [b]) => a.localeCompare(b)))
  };
}

// ---------------------------------------------------------------------------------------------
// Zip: read with node-stream-zip (what the server uses), write a minimal deflate archive

export async function readZipEntries(zipBytes, names) {
  const StreamZip = repoRequire('node-stream-zip');
  const tmp = await fsp.mkdtemp(path.join(os.tmpdir(), 'difftest-zip-'));
  const file = path.join(tmp, 'archive.zip');
  await fsp.writeFile(file, zipBytes);
  const zip = new StreamZip.async({ file });
  try {
    const out = {};
    for (const name of names) out[name] = await zip.entryData(name);
    return out;
  } finally {
    await zip.close();
    await fsp.rm(tmp, { recursive: true, force: true });
  }
}

/** A plain zip (deflate, no data descriptors, fixed 1980-01-01 timestamps) from [{ name, data }]. */
export function makeZip(entries) {
  const DOS_TIME = 0, DOS_DATE = (0 << 9) | (1 << 5) | 1;
  const chunks = [];
  const central = [];
  let offset = 0;
  for (const { name, data } of entries) {
    const nameBytes = Buffer.from(name, 'utf8');
    const compressed = zlib.deflateRawSync(data, { level: 9 });
    const crc = zlib.crc32(data) >>> 0;
    const local = Buffer.alloc(30);
    local.writeUInt32LE(0x04034b50, 0);
    local.writeUInt16LE(20, 4);            // version needed: 2.0 (deflate)
    local.writeUInt16LE(0, 6);             // flags
    local.writeUInt16LE(8, 8);             // method: deflate
    local.writeUInt16LE(DOS_TIME, 10);
    local.writeUInt16LE(DOS_DATE, 12);
    local.writeUInt32LE(crc, 14);
    local.writeUInt32LE(compressed.length, 18);
    local.writeUInt32LE(data.length, 22);
    local.writeUInt16LE(nameBytes.length, 26);
    local.writeUInt16LE(0, 28);            // extra length
    chunks.push(local, nameBytes, compressed);

    const header = Buffer.alloc(46);
    header.writeUInt32LE(0x02014b50, 0);
    header.writeUInt16LE(20, 4);           // version made by
    header.writeUInt16LE(20, 6);           // version needed
    header.writeUInt16LE(0, 8);
    header.writeUInt16LE(8, 10);
    header.writeUInt16LE(DOS_TIME, 12);
    header.writeUInt16LE(DOS_DATE, 14);
    header.writeUInt32LE(crc, 16);
    header.writeUInt32LE(compressed.length, 20);
    header.writeUInt32LE(data.length, 24);
    header.writeUInt16LE(nameBytes.length, 28);
    header.writeUInt16LE(0, 30);           // extra length
    header.writeUInt16LE(0, 32);           // comment length
    header.writeUInt16LE(0, 34);           // disk number
    header.writeUInt16LE(0, 36);           // internal attributes
    header.writeUInt32LE(0, 38);           // external attributes
    header.writeUInt32LE(offset, 42);
    central.push(header, nameBytes);
    offset += local.length + nameBytes.length + compressed.length;
  }
  const centralBytes = Buffer.concat(central);
  const end = Buffer.alloc(22);
  end.writeUInt32LE(0x06054b50, 0);
  end.writeUInt16LE(0, 4);
  end.writeUInt16LE(0, 6);
  end.writeUInt16LE(entries.length, 8);
  end.writeUInt16LE(entries.length, 10);
  end.writeUInt32LE(centralBytes.length, 12);
  end.writeUInt32LE(offset, 16);
  end.writeUInt16LE(0, 20);
  return Buffer.concat([...chunks, centralBytes, end]);
}

// ---------------------------------------------------------------------------------------------
// CSV exactly as the server parses it (src/utils/csvParser.ts), so generated calls use the same names

export function parseCSV(content) {
  const lines = content.trim().split('\n');
  if (lines.length < 2) return [];
  const headers = parseCSVLine(lines[0]);
  return lines.slice(1).map(line => {
    const values = parseCSVLine(line);
    const row = {};
    headers.forEach((header, index) => { row[header] = values[index] || ''; });
    return row;
  });
}

function parseCSVLine(line) {
  const result = [];
  let current = '', inQuotes = false, i = 0;
  while (i < line.length) {
    const char = line[i];
    if (char === '"') {
      if (inQuotes && line[i + 1] === '"') { current += '"'; i += 2; } else { inQuotes = !inQuotes; i++; }
    } else if (char === ',' && !inQuotes) {
      result.push(current.trim()); current = ''; i++;
    } else {
      current += char; i++;
    }
  }
  result.push(current.trim());
  return result;
}

// ---------------------------------------------------------------------------------------------
// Seeded random numbers (mulberry32 over an FNV-1a hash of the seed text)

export function rng(seedText) {
  let h = 0x811c9dc5;
  for (const ch of Buffer.from(String(seedText), 'utf8')) { h ^= ch; h = Math.imul(h, 0x01000193); }
  let a = h >>> 0;
  const next = () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
  const int = n => Math.floor(next() * n);
  const pick = list => list[int(list.length)];
  const shuffle = list => {
    const out = [...list];
    for (let i = out.length - 1; i > 0; i--) { const j = int(i + 1); [out[i], out[j]] = [out[j], out[i]]; }
    return out;
  };
  const sample = (list, n) => shuffle(list).slice(0, Math.min(n, list.length));
  return { next, int, pick, shuffle, sample, chance: p => next() < p };
}
