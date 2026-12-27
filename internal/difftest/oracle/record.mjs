#!/usr/bin/env node
// Record one corpus: everything the server reads from upstream, fetched at (nearly) the same instant.
//
//   node internal/difftest/oracle/record.mjs <outDir> [--name NAME] [--delay SECONDS | --at EPOCH_MS]
//   node internal/difftest/oracle/record.mjs --probe [SECONDS]     (prints feed header ages, writes nothing)
//
// <outDir> gets meta.json plus one file per URL (gzipped, except the zip). From the 5.6 MB GTFS zip
// only stops.txt, transfers.txt and routes.txt are kept, re-packed byte for byte into a small zip.
// The real-time URLs are requested together; if any of them fails the whole snapshot is taken again,
// so a corpus never mixes instants. Nothing is written unless every download succeeded.
import fs from 'node:fs';
import path from 'node:path';
import zlib from 'node:zlib';
import { UPSTREAM, GTFS_FILES, CORPUS_ROOT, decodeFeed, feedSummary, readZipEntries, makeZip, sha256 } from './lib.mjs';

const USER_AGENT = 'node';
const SNAPSHOT_ATTEMPTS = 6;
const STATIC_ATTEMPTS = 5;
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));

async function get(entry, timeoutMs) {
  const requestedAt = Date.now();
  const res = await fetch(entry.url, { headers: { 'User-Agent': USER_AGENT }, signal: AbortSignal.timeout(timeoutMs) });
  const body = Buffer.from(await res.arrayBuffer());
  return {
    entry, requestedAt, receivedAt: Date.now(),
    status: res.status, statusText: res.statusText, contentType: res.headers.get('content-type'), body
  };
}

/** Throws unless the response is what the server could use. Returns details worth keeping in meta.json. */
async function validate(result) {
  const { entry, status, body } = result;
  if (status !== 200) throw new Error(`HTTP ${status}`);
  if (body.length === 0) throw new Error('empty body');
  if (entry.kind === 'feed') {
    const decoded = await decodeFeed(body);
    if (!Array.isArray(decoded.entity)) throw new Error('feed has no entity list');
    const summary = feedSummary(decoded);
    if (!Number.isFinite(summary.headerTimestamp)) throw new Error('feed has no header timestamp');
    return { feed: { name: entry.feed, ...summary } };
  }
  if (entry.kind === 'json') {
    const parsed = JSON.parse(body.toString('utf8'));
    const rows = Array.isArray(parsed) ? parsed.length : Array.isArray(parsed?.entity) ? parsed.entity.length : null;
    if (rows === null || rows === 0) throw new Error('JSON has no rows');
    return { rows };
  }
  if (entry.kind === 'zip') {
    const files = await readZipEntries(body, GTFS_FILES);
    for (const name of GTFS_FILES) if (!files[name]?.length) throw new Error(`zip has no ${name}`);
    return { files };
  }
  throw new Error(`unknown kind ${entry.kind}`);
}

async function getStatic(entry) {
  let lastError;
  for (let attempt = 1; attempt <= STATIC_ATTEMPTS; attempt++) {
    try {
      const result = await get(entry, 120000);
      return { ...result, attempts: attempt, details: await validate(result) };
    } catch (error) {
      lastError = error;
      console.error(`  ${entry.key}: attempt ${attempt} failed (${error.message})`);
      await sleep(2000 * attempt);
    }
  }
  throw new Error(`${entry.key}: giving up after ${STATIC_ATTEMPTS} attempts: ${lastError.message}`);
}

/** One instant: all real-time URLs requested together. Any failure fails the snapshot. */
async function snapshot() {
  const capturedAt = Date.now();
  const results = await Promise.all(UPSTREAM.filter(u => !u.static).map(async entry => {
    try {
      const result = await get(entry, 20000);
      return { ...result, details: await validate(result) };
    } catch (error) {
      return { entry, error };
    }
  }));
  return { capturedAt, results };
}

async function record(outDir, name) {
  const staticPromise = Promise.all(UPSTREAM.filter(u => u.static).map(getStatic));
  let taken = null;
  let failures = [];
  for (let attempt = 1; attempt <= SNAPSHOT_ATTEMPTS; attempt++) {
    const snap = await snapshot();
    const failed = snap.results.filter(r => r.error);
    if (failed.length === 0) { taken = { ...snap, attempt }; break; }
    failures.push({ attempt, at: snap.capturedAt, failed: failed.map(r => `${r.entry.key}: ${r.error.message}`) });
    console.error(`  snapshot attempt ${attempt} failed: ${failed.map(r => `${r.entry.key} (${r.error.message})`).join(', ')}`);
    await sleep(3000);
  }
  if (!taken) throw new Error(`no complete snapshot after ${SNAPSHOT_ATTEMPTS} attempts`);
  const staticResults = await staticPromise;

  fs.mkdirSync(outDir, { recursive: true });
  const responses = {};
  for (const result of [...taken.results, ...staticResults]) {
    const { entry } = result;
    let stored = result.body;
    const record = {
      key: entry.key, file: entry.file, encoding: entry.encoding,
      status: result.status, statusText: result.statusText, contentType: result.contentType,
      bytes: result.body.length, sha256: sha256(result.body),
      requestedAt: result.requestedAt, receivedAt: result.receivedAt
    };
    if (entry.kind === 'feed') record.feed = result.details.feed;
    if (entry.kind === 'json') record.rows = result.details.rows;
    if (entry.kind === 'zip') {
      // Keep only what the server extracts; the bytes of the three files are unchanged.
      const files = result.details.files;
      stored = makeZip(GTFS_FILES.map(file => ({ name: file, data: files[file] })));
      const reread = await readZipEntries(stored, GTFS_FILES);
      for (const file of GTFS_FILES) if (!reread[file].equals(files[file])) throw new Error(`repacked ${file} differs`);
      record.original = { bytes: result.body.length, sha256: sha256(result.body) };
      record.bytes = stored.length;
      record.sha256 = sha256(stored);
      record.files = Object.fromEntries(GTFS_FILES.map(file => [file, { bytes: files[file].length, sha256: sha256(files[file]) }]));
    }
    if (result.attempts > 1) record.attempts = result.attempts;
    fs.writeFileSync(path.join(outDir, entry.file), entry.encoding === 'gzip' ? zlib.gzipSync(stored, { level: 9 }) : stored);
    responses[entry.url] = record;
  }
  const meta = {
    name,
    capturedAt: taken.capturedAt,
    capturedAtIso: new Date(taken.capturedAt).toISOString(),
    recorder: { userAgent: USER_AGENT, node: process.version, snapshotAttempt: taken.attempt, failedAttempts: failures },
    responses
  };
  fs.writeFileSync(path.join(outDir, 'meta.json'), JSON.stringify(meta, null, 2) + '\n');
  return meta;
}

async function probe(seconds) {
  const feeds = UPSTREAM.filter(u => u.kind === 'feed');
  const until = Date.now() + seconds * 1000;
  console.log(`time(s)  ${feeds.map(f => f.feed.padStart(9)).join('')}   (age of each feed header in seconds)`);
  const start = Date.now();
  while (Date.now() < until) {
    const at = Date.now();
    const ages = await Promise.all(feeds.map(async entry => {
      try {
        const result = await get(entry, 20000);
        return String(Math.round(at / 1000 - (await validate(result)).feed.headerTimestamp));
      } catch {
        return 'x';
      }
    }));
    console.log(`${String(Math.round((at - start) / 1000)).padStart(7)}  ${ages.map(a => a.padStart(9)).join('')}`);
    await sleep(Math.max(0, 5000 - (Date.now() - at)));
  }
}

const args = process.argv.slice(2);
const flag = name => { const i = args.indexOf(name); return i === -1 ? undefined : args.splice(i, 2)[1]; };
if (args[0] === '--probe') {
  await probe(Number(args[1] ?? 30));
} else {
  const nameFlag = flag('--name'), delay = flag('--delay'), at = flag('--at');
  const outArg = args[0];
  if (!outArg) {
    console.error('usage: record.mjs <outDir> [--name NAME] [--delay SECONDS | --at EPOCH_MS]   |   record.mjs --probe [SECONDS]');
    process.exit(2);
  }
  const outDir = path.isAbsolute(outArg) || outArg.includes(path.sep) ? path.resolve(outArg) : path.join(CORPUS_ROOT, outArg);
  const name = nameFlag ?? path.basename(outDir);
  if (fs.existsSync(path.join(outDir, 'meta.json'))) {
    console.error(`${outDir} already holds a corpus; choose another directory`);
    process.exit(2);
  }
  const wait = at !== undefined ? Number(at) - Date.now() : delay !== undefined ? Number(delay) * 1000 : 0;
  if (wait > 0) await sleep(wait);
  const meta = await record(outDir, name);
  const feeds = Object.values(meta.responses).filter(r => r.feed);
  console.log(`${name}: captured ${meta.capturedAtIso} (${meta.capturedAt}) -> ${outDir}`);
  for (const r of feeds) {
    console.log(`  ${r.feed.name.padEnd(9)} header ${Math.round(meta.capturedAt / 1000 - r.feed.headerTimestamp)}s old, ${r.feed.tripUpdates} trips, ${r.feed.vehicles} vehicles, ${r.bytes} bytes`);
  }
  for (const r of Object.values(meta.responses).filter(r => !r.feed)) {
    console.log(`  ${r.key.padEnd(9)} ${r.status} ${r.contentType} ${r.bytes} bytes${r.rows ? `, ${r.rows} rows` : ''}`);
  }
}
