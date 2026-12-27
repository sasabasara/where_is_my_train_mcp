#!/usr/bin/env node
// Derive a corpus from a recorded one: an injected fault, or (reroute) synthetic route IDs.
// Recorded bytes are never altered in place:
// a derived corpus is a meta.json that points at the source corpus's files ("../B/gtfs-l.pb.gz"),
// plus only the files that differ.
//
//   node derive.mjs partial <source> <out> --feed 1234567s --drop-routes 3,4
//       The fault production sees from the MTA: a feed that arrives without some routes. Every
//       entity (trip update or vehicle) of the listed routes is cut out of the feed. The remaining
//       bytes are the MTA's own (entities are removed at the protobuf wire level, nothing is
//       re-serialised); the result is checked by decoding it with protobufjs and the server's schema.
//
//   node derive.mjs reroute <source> <out> --map 6=6X,7=7X,F=FX [--every 3]
//       SYNTHETIC data, for services the recording did not catch (express trains only run on weekday
//       rush hours). Every Nth trip update of each listed route, counted per route in feed order,
//       and the vehicle entity of the same trip, get the other route_id. Only those entities are
//       re-encoded (protobufjs, the server's schema); everything else is copied byte for byte. The
//       result is checked by decoding: same number of entities, and nothing but route_id differs.
//
//   node derive.mjs fault <source> <out> [--status KEY=CODE]... [--empty KEY]... [--garbage KEY]... [--body KEY=TEXT]... [--file KEY=PATH]...
//       KEY is feed:<name> | feeds (all eight) | alerts | outages | equipment | stations | gtfs.
//       --status answers with that HTTP status and an empty body, --empty with 200 and no bytes,
//       --garbage with 200 and bytes that are neither protobuf nor JSON nor a zip,
//       --body with 200 and the given text (for example '{}' or '[]'),
//       --file with 200 and the bytes of a file (other real data for that URL, e.g. a test fixture).
import fs from 'node:fs';
import path from 'node:path';
import zlib from 'node:zlib';
import { STATUS_CODES } from 'node:http';
import { CORPUS_ROOT, FEEDS, loadCorpus, decodeFeed, feedSummary, gtfsRoot, repoRequire, sha256, urlOfKey } from './lib.mjs';

const corpusDir = arg => (path.isAbsolute(arg) || arg.includes(path.sep) ? path.resolve(arg) : path.join(CORPUS_ROOT, arg));

function startDerived(sourceArg, outArg, how) {
  const source = loadCorpus(corpusDir(sourceArg));
  const outDir = corpusDir(outArg);
  if (fs.existsSync(path.join(outDir, 'meta.json'))) throw new Error(`${outDir} already holds a corpus`);
  fs.mkdirSync(outDir, { recursive: true });
  const rel = path.relative(outDir, source.dir).split(path.sep).join('/');
  const responses = {};
  for (const [url, response] of Object.entries(source.meta.responses)) {
    responses[url] = { ...response, file: `${rel}/${response.file}` };
  }
  const meta = {
    name: path.basename(outDir),
    capturedAt: source.meta.capturedAt,
    capturedAtIso: source.meta.capturedAtIso,
    derived: { from: source.meta.name, how },
    responses
  };
  return { source, outDir, meta, finish: () => fs.writeFileSync(path.join(outDir, 'meta.json'), JSON.stringify(meta, null, 2) + '\n') };
}

/** Top-level fields of a serialised FeedMessage as byte ranges: header = 1, entity = 2 (repeated). */
function topLevelFields(buf) {
  const { Reader } = repoRequire('protobufjs');
  const reader = Reader.create(buf);
  const fields = [];
  while (reader.pos < reader.len) {
    const start = reader.pos;
    const tag = reader.uint32();
    const field = tag >>> 3, wireType = tag & 7;
    let payload = null;
    if (wireType === 2) {
      const length = reader.uint32();
      payload = [reader.pos, reader.pos + length];
      reader.skip(length);
    } else {
      reader.skipType(wireType);
    }
    fields.push({ field, wireType, start, end: reader.pos, payload });
  }
  return fields;
}

async function partial(sourceArg, outArg, feedName, routes) {
  if (!FEEDS[feedName]) throw new Error(`unknown feed "${feedName}"`);
  const dropped = new Set(routes);
  const d = startDerived(sourceArg, outArg, `feed ${feedName}: every entity of routes ${routes.join(', ')} removed`);
  const url = FEEDS[feedName];
  const original = d.source.get(url).body;
  const FeedEntity = (await gtfsRoot()).lookupType('transit_realtime.FeedEntity');

  const kept = [];
  const removed = {};
  for (const part of topLevelFields(original)) {
    if (part.field === 2 && part.wireType === 2) {
      const entity = FeedEntity.toObject(FeedEntity.decode(original.subarray(...part.payload)), { longs: String, enums: String });
      const route = entity.tripUpdate?.trip?.routeId ?? entity.vehicle?.trip?.routeId;
      if (dropped.has(route)) {
        const kind = entity.tripUpdate ? 'tripUpdates' : entity.vehicle ? 'vehicles' : 'other';
        removed[route] ??= { tripUpdates: 0, vehicles: 0, other: 0 };
        removed[route][kind]++;
        continue;
      }
    }
    kept.push(original.subarray(part.start, part.end));
  }
  const result = Buffer.concat(kept);

  // The cut feed must decode to exactly the original minus the dropped routes.
  const before = await decodeFeed(original), after = await decodeFeed(result);
  const routeOf = e => e.tripUpdate?.trip?.routeId ?? e.vehicle?.trip?.routeId;
  const expected = { ...before, entity: before.entity.filter(e => !dropped.has(routeOf(e))) };
  if (JSON.stringify(after) !== JSON.stringify(expected)) throw new Error('cut feed does not decode to the original minus the dropped routes');
  if (after.entity.length === before.entity.length) throw new Error(`feed ${feedName} has no entities of routes ${routes.join(', ')}`);

  const file = d.source.meta.responses[url].file;
  fs.writeFileSync(path.join(d.outDir, file), zlib.gzipSync(result, { level: 9 }));
  d.meta.responses[url] = {
    ...d.source.meta.responses[url], file, bytes: result.length, sha256: sha256(result),
    feed: { name: feedName, ...feedSummary(after) }
  };
  d.meta.derived.removed = removed;
  d.meta.derived.entitiesBefore = before.entity.length;
  d.meta.derived.entitiesAfter = after.entity.length;
  d.finish();
  console.log(`${d.meta.name}: ${feedName} ${before.entity.length} -> ${after.entity.length} entities; removed ${JSON.stringify(removed)}`);
}

async function reroute(sourceArg, outArg, mapping, every) {
  const routes = Object.keys(mapping);
  const d = startDerived(sourceArg, outArg,
    `SYNTHETIC: every ${every}${every === 3 ? 'rd' : 'th'} trip update of routes ${routes.join(', ')} (per route, in feed order) and the vehicle of the same trip ` +
    `carry route_id ${routes.map(r => mapping[r]).join(', ')} instead; nothing else differs`);
  d.meta.derived.synthetic = true;
  d.meta.derived.changed = {};
  const FeedEntity = (await gtfsRoot()).lookupType('transit_realtime.FeedEntity');
  const { Writer } = repoRequire('protobufjs');
  const tripOf = entity => entity?.tripUpdate?.trip ?? entity?.vehicle?.trip;
  const keyOf = trip => JSON.stringify([trip.routeId, trip.tripId, trip.startDate ?? null]);

  for (const [feedName, url] of Object.entries(FEEDS)) {
    const original = d.source.get(url).body;
    const parts = topLevelFields(original);
    const entities = parts.map(part => (part.field === 2 && part.wireType === 2 ? FeedEntity.decode(original.subarray(...part.payload)) : null));

    // Which trips: every Nth trip update of each route, starting with its first
    const seen = {};
    const picked = new Set();
    for (const entity of entities) {
      const trip = entity?.tripUpdate?.trip;
      if (!trip || !(trip.routeId in mapping)) continue;
      seen[trip.routeId] = (seen[trip.routeId] ?? 0) + 1;
      if ((seen[trip.routeId] - 1) % every === 0) picked.add(keyOf(trip));
    }
    if (picked.size === 0) continue;

    const out = [];
    parts.forEach((part, i) => {
      const entity = entities[i];
      const trip = tripOf(entity);
      if (!trip || !picked.has(keyOf(trip))) {
        out.push(original.subarray(part.start, part.end));
        return;
      }
      const from = trip.routeId;
      const counts = (d.meta.derived.changed[`${from} -> ${mapping[from]}`] ??= { feed: feedName, tripUpdates: 0, vehicles: 0, of: seen[from] });
      counts[entity.tripUpdate ? 'tripUpdates' : 'vehicles']++;
      trip.routeId = mapping[from];
      const body = FeedEntity.encode(entity).finish();
      out.push(Writer.create().uint32((2 << 3) | 2).uint32(body.length).finish(), body);
    });
    const result = Buffer.concat(out);

    // Decoded as the server decodes it, the new feed is the old one with those route IDs replaced.
    const before = await decodeFeed(original), after = await decodeFeed(result);
    if (before.entity.length !== after.entity.length) throw new Error(`${feedName}: ${before.entity.length} entities became ${after.entity.length}`);
    let replaced = 0;
    for (const entity of before.entity) {
      const trip = tripOf(entity);
      if (trip && picked.has(keyOf(trip))) { trip.routeId = mapping[trip.routeId]; replaced++; }
    }
    if (JSON.stringify(before) !== JSON.stringify(after)) throw new Error(`${feedName}: something other than route_id changed`);

    const file = d.source.meta.responses[url].file;
    fs.writeFileSync(path.join(d.outDir, file), zlib.gzipSync(result, { level: 9 }));
    d.meta.responses[url] = {
      ...d.source.meta.responses[url], file, bytes: result.length, sha256: sha256(result),
      feed: { name: feedName, ...feedSummary(after) }
    };
    console.log(`${d.meta.name}: ${feedName}: route_id replaced in ${replaced} of ${after.entity.length} entities, ${original.length} -> ${result.length} bytes`);
  }
  const missing = routes.filter(route => !Object.keys(d.meta.derived.changed).some(key => key.startsWith(`${route} -> `)));
  if (missing.length > 0) throw new Error(`no trip updates of route(s) ${missing.join(', ')} in ${d.source.meta.name}`);
  d.finish();
  for (const [change, counts] of Object.entries(d.meta.derived.changed)) {
    console.log(`  ${change}: ${counts.tripUpdates} of ${counts.of} trip updates, ${counts.vehicles} vehicles (feed ${counts.feed})`);
  }
}

function fault(sourceArg, outArg, options) {
  const expand = key => key === 'feeds' ? Object.keys(FEEDS).map(name => `feed:${name}`) : [key];
  const how = [];
  const d = startDerived(sourceArg, outArg, how);
  const replace = (key, fields, body, fileName) => {
    for (const k of expand(key)) {
      const url = urlOfKey(k);
      let file = null;
      if (body !== null) {
        file = fileName;
        fs.writeFileSync(path.join(d.outDir, file), body);
      }
      const base = d.source.meta.responses[url];
      d.meta.responses[url] = {
        key: base.key, file: file ?? 'empty.bin', encoding: 'identity', contentType: base.contentType,
        bytes: body?.length ?? 0, ...fields
      };
      if (body === null) fs.writeFileSync(path.join(d.outDir, 'empty.bin'), Buffer.alloc(0));
    }
  };
  for (const [key, code] of options.status) {
    const status = Number(code);
    replace(key, { status, statusText: STATUS_CODES[status] ?? '', contentType: 'text/plain' }, null);
    how.push(`${key}: HTTP ${status}`);
  }
  for (const key of options.empty) {
    replace(key, { status: 200, statusText: 'OK' }, null);
    how.push(`${key}: 200 with an empty body`);
  }
  for (const key of options.garbage) {
    replace(key, { status: 200, statusText: 'OK' }, Buffer.from('<html><body>Service temporarily unavailable</body></html>\n'), 'garbage.bin');
    how.push(`${key}: 200 with an HTML error page`);
  }
  for (const [key, text] of options.body) {
    const name = `body-${key.replace(/[^a-z0-9]+/gi, '-')}.bin`;
    replace(key, { status: 200, statusText: 'OK' }, Buffer.from(text), name);
    how.push(`${key}: 200 with body ${text}`);
  }
  for (const [key, file] of options.file) {
    const name = `file-${key.replace(/[^a-z0-9]+/gi, '-')}${path.extname(file)}`;
    replace(key, { status: 200, statusText: 'OK' }, fs.readFileSync(path.resolve(file)), name);
    how.push(`${key}: 200 with the contents of ${file}`);
  }
  if (how.length === 0) throw new Error('fault: nothing to change');
  d.meta.derived.how = how.join('; ');
  d.finish();
  console.log(`${d.meta.name}: ${d.meta.derived.how}`);
}

const [command, sourceArg, outArg, ...rest] = process.argv.slice(2);
const values = name => rest.flatMap((arg, i) => (arg === name ? [rest[i + 1]] : []));
const pairs = name => values(name).map(v => { const at = v.indexOf('='); return [v.slice(0, at), v.slice(at + 1)]; });
try {
  if (command === 'partial' && sourceArg && outArg) {
    const feed = values('--feed')[0] ?? '1234567s';
    const routes = (values('--drop-routes')[0] ?? '3,4').split(',').map(s => s.trim()).filter(Boolean);
    await partial(sourceArg, outArg, feed, routes);
  } else if (command === 'reroute' && sourceArg && outArg) {
    const mapping = Object.fromEntries((values('--map')[0] ?? '').split(',').filter(Boolean).map(pair => pair.split('=').map(s => s.trim())));
    const every = Number(values('--every')[0] ?? 3);
    if (Object.keys(mapping).length === 0 || Object.values(mapping).some(v => !v) || !(every >= 1)) throw new Error('reroute needs --map FROM=TO[,FROM=TO...] and --every N >= 1');
    await reroute(sourceArg, outArg, mapping, every);
  } else if (command === 'fault' && sourceArg && outArg) {
    fault(sourceArg, outArg, { status: pairs('--status'), empty: values('--empty'), garbage: values('--garbage'), body: pairs('--body'), file: pairs('--file') });
  } else {
    console.error('usage: derive.mjs partial <source> <out> [--feed 1234567s] [--drop-routes 3,4]\n       derive.mjs reroute <source> <out> --map 6=6X,7=7X,F=FX [--every 3]\n       derive.mjs fault <source> <out> [--status KEY=CODE] [--empty KEY] [--garbage KEY] [--body KEY=TEXT] [--file KEY=PATH]');
    process.exit(2);
  }
} catch (error) {
  console.error(`derive: ${error.message}`);
  process.exit(1);
}
