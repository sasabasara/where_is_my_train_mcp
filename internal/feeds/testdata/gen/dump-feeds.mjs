// Writes what the TypeScript server saw for each saved feed, so that the Go
// decoder can be compared with it (parity_test.go).
//
// The feeds are decoded exactly as src/services/mtaService.ts did: protobufjs,
// the two schemas in src/schemas, and
// toObject({ longs: String, enums: String, bytes: String, arrays: true }).
//
//   parity/<set>--<name>.jsonl.gz  one JSON value per line: the header, then
//                                  every entity
//   parity/rejected.txt            the feeds protobufjs refuses to decode, with
//                                  its error message
//
// Run from the repository root (after make-edge-feeds.mjs, if that changed):
//   node internal/feeds/testdata/gen/dump-feeds.mjs
import protobuf from 'protobufjs';
import { readFileSync, readdirSync, writeFileSync } from 'node:fs';
import { gunzipSync, gzipSync } from 'node:zlib';

const testdata = 'internal/feeds/testdata';
const decodable = ['live', 'mta-numbered-2026-10-11', 'edge', 'divergent'];

const root = await protobuf.load(['src/schemas/gtfs-realtime.proto', 'src/schemas/nyct-subway.proto']);
const FeedMessage = root.lookupType('transit_realtime.FeedMessage');

const feedsIn = set => readdirSync(`${testdata}/${set}`).filter(f => f.endsWith('.pb.gz')).sort()
  .map(file => [file.slice(0, -'.pb.gz'.length), gunzipSync(readFileSync(`${testdata}/${set}/${file}`))]);

const decode = buffer => FeedMessage.toObject(FeedMessage.decode(buffer), {
  longs: String,
  enums: String,
  bytes: String,
  arrays: true
});

for (const set of decodable) {
  for (const [name, buffer] of feedsIn(set)) {
    const decoded = decode(buffer);
    const lines = [decoded.header, ...decoded.entity].map(value => JSON.stringify(value));
    writeFileSync(`${testdata}/parity/${set}--${name}.jsonl.gz`, gzipSync(lines.join('\n') + '\n', { level: 9 }));
    console.log(`${set}/${name}: ${decoded.entity.length} entities`);
  }
}

const rejected = [];
for (const [name, buffer] of feedsIn('rejected')) {
  try {
    decode(buffer);
  } catch (error) {
    rejected.push(`${name}\t${error.message}`);
    console.log(`rejected/${name}: ${error.message}`);
    continue;
  }
  throw new Error(`rejected/${name} was decoded; it belongs in another set`);
}
writeFileSync(`${testdata}/parity/rejected.txt`, rejected.join('\n') + '\n');
