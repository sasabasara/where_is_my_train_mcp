// Records what the TypeScript server's logging helpers write, as golden data
// for the Go port: logToolCall and logToolResult (src/index.ts),
// detectClientType (src/app.ts) and redactToolArgs (src/utils/logging.ts), run
// on inputs chosen to reach every branch and the odd corners of JavaScript's
// conversions. The first three are not exported, so their source is taken from
// the built files and evaluated here.
//
// Usage, from the repo root, with the TypeScript server built (npm run build):
//   node internal/server/testdata/record-ts-logging.mjs

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(here, '..', '..', '..');
const dist = path.join(repoRoot, 'dist', 'src');
const { redactToolArgs } = await import(pathToFileURL(path.join(dist, 'utils', 'logging.js')));

// The source of a top-level or nested `function name(...) {...}`, by brace matching.
function functionSource(file, name) {
  const text = fs.readFileSync(path.join(dist, file), 'utf8');
  const start = text.indexOf(`function ${name}(`);
  if (start < 0) throw new Error(`${name} not found in ${file}`);
  let depth = 0;
  for (let i = text.indexOf('{', start); i < text.length; i++) {
    if (text[i] === '{') depth++;
    if (text[i] === '}' && --depth === 0) return text.slice(start, i + 1);
  }
  throw new Error(`${name}: unbalanced braces`);
}

const lines = [];
const fakeConsole = { log: line => lines.push(line) };
const make = (file, name) => new Function('redactToolArgs', 'console', `${functionSource(file, name)}; return ${name};`)(redactToolArgs, fakeConsole);
const logToolCall = make('index.js', 'logToolCall');
const logToolResult = make('index.js', 'logToolResult');
const detectClientType = make('app.js', 'detectClientType');
const logged = fn => { lines.length = 0; fn(); if (lines.length !== 1) throw new Error(`${lines.length} lines logged`); return lines[0]; };

// ---- logToolResult: the handler's text -> the "completed" line ----
const ok = data => JSON.stringify({ status: 'success', data, message: 'm', metadata: { timestamp: 1 } });
const resultTexts = [
  '', 'not json', 'null', '5', '"abc"', '[]', 'true', '{}', ' {"status":"success","data":{}} ',
  JSON.stringify({ status: 'error', data: null, message: 'Please provide a valid station name.' }),
  JSON.stringify({ status: 'error', data: [1, 2] }),
  JSON.stringify({ status: 'error', message: 404 }),
  JSON.stringify({ status: 'error', message: null }),
  JSON.stringify({ status: 'error', message: { a: 1 } }),
  JSON.stringify({ status: 'error', message: ['a', null, ['b', 1.5]] }),
  JSON.stringify({ status: 'error', message: 'Señal “rota” \u2028 <&> 🚇' }),
  JSON.stringify({ status: 'Error', data: {} }),
  ok([]), ok([{}, {}, {}]), ok(null), ok('text'), ok(7), ok(true), ok({}),
  ok({ ambiguous: true, options: [1, 2, 3, 4] }), ok({ ambiguous: true }), ok({ ambiguous: true, options: null }),
  ok({ ambiguous: 'yes', options: 'abc' }), ok({ ambiguous: 1, options: 5 }), ok({ ambiguous: false, stations: [1] }),
  ok({ ambiguous: true, options: [], stations: [1, 2] }),
  ok({ stations: [] }), ok({ stations: [1, 2] }), ok({ stations: 'abc' }), ok({ stations: 7 }), ok({ stations: {} }), ok({ stations: '' , arrivals: [1] }),
  ok({ stations: [1], arrivals: [1, 2] }),
  ok({ arrivals: [] }), ok({ arrivals: [1, 2, 3] }), ok({ arrivals: true }),
  ok({ alerts: [], total: 14 }), ok({ alerts: [1] }), ok({ alerts: [1], total: '3' }), ok({ alerts: [1], total: 1.5 }), ok({ alerts: [1], total: 1e21 }), ok({ alerts: [1], total: null }),
  ok({ disruptions: [], systemStatus: 'normal' }), ok({ disruptions: [1, 2], systemStatus: 'disrupted' }), ok({ disruptions: [1] }), ok({ disruptions: 'x', systemStatus: 3 }),
  ok({ outages: [], total: 0 }), ok({ outages: [1, 2], total: 6 }), ok({ outages: [1] }),
  ok({ connections: [], lines: ['4', '5', '6'] }), ok({ connections: [1] }), ok({ connections: [1], lines: null }), ok({ connections: [1], lines: 'ab' }), ok({ connections: [1], lines: 3 }),
  ok({ activeTrips: 552, activeAlerts: 17 }), ok({ activeTrips: 0, activeAlerts: 0 }), ok({ activeTrips: null }), ok({ activeTrips: 3 }), ok({ activeTrips: '9', activeAlerts: [1, 2] }),
  ok({ line: 'L' }), ok({ total: 4, returned: 4 }),
  '{"status":"success","data":{"stations":[1],"stations":[1,2,3]}}',
  '{"data":{"arrivals":[1]},"status":"success","data":{"alerts":[1],"total":2}}'
];
const toolResults = resultTexts.map(text => ({
  text, line: logged(() => logToolResult('some_tool', { content: [{ type: 'text', text }] }))
}));

// ---- logToolCall: the accepted arguments -> the "called" line ----
const callArgs = [
  ['find_station', { query: 'union square' }],
  ['find_station', { query: '' }],
  ['find_station', { query: 'Señal "rota" \\ \u2028 <&> 🚇 \b\f\n\r\t\u0000\u001f' }],
  ['nearest_station', { lat: 40.735912345, lon: -73.990612345, limit: 2 }],
  ['nearest_station', { lat: 40.7, lon: -74 }],
  ['nearest_station', { lat: 40.7, lon: -74, limit: 5, radius: 800.5, accessible_only: true, service_filter: ['A', '7'] }],
  ['nearest_station', { lat: 40.7, lon: -74, service_filter: [] }],
  ['next_trains', { station: 'times square', limit: 3, line: '1' }],
  ['next_trains', { stop_id: '635N', limit: 1e21 }],
  ['next_trains', { limit: 1e-7 }],
  ['next_trains', { limit: -0 }],
  ['next_trains', { limit: 0.1 + 0.2 }],
  ['next_trains', { limit: 123456789012345680000 }],
  ['service_status', {}],
  ['subway_alerts', { active_only: false, category: 'DELAYS' }],
  ['find_station', { lat: 1, lon: 2, query: 'x' }]
];
const toolCalls = callArgs.map(([tool, args]) => ({ tool, args, line: logged(() => logToolCall(tool, args)) }));

// ---- detectClientType ----
const userAgents = [
  null, '', 'curl/8.7.1', 'Claude-User', 'claude-code/2.1.0 (cli)', 'node', 'undici', 'node-fetch/1.0', 'Mozilla/5.0 (Macintosh) Chrome/131',
  'python-httpx/0.27.0', 'Go-http-client/1.1', 'Mozilla/5.0 (compatible; curl)', 'node Claude', 'Mozilla/5.0 Claude/1.0 Electron', 'CURL/8', 'Node', 'mcp-remote undici'
];
const clientTypes = userAgents.map(userAgent => ({ userAgent, clientType: detectClientType(userAgent ?? undefined) }));

// ---- redactToolArgs ----
const redactInputs = [
  ['nearest_station', { lat: 1, lon: 2, limit: 3 }], ['nearest_station', {}], ['nearest_station', null], ['nearest_station', [1, 2]], ['nearest_station', 'x'], ['nearest_station', 5], ['nearest_station', true],
  ['find_station', { lat: 1, lon: 2, query: 'x' }], [null, { lat: 1 }], [{ a: 1 }, { lat: 1, lon: 2 }], [0, { lat: 1 }], ['NEAREST_STATION', { lat: 1 }]
];
const redactions = redactInputs.map(([tool, args]) => ({ tool, args, result: redactToolArgs(tool, args) }));

// ---- JSON.parse then JSON.stringify: how arguments are written to the log ----
const jsonTexts = [
  '{"b":1,"a":2,"10":3,"9":4,"01":5,"-1":6,"1.5":7,"4294967294":8,"4294967295":9}',
  '{"a":1,"b":2,"a":3}', '{"__proto__":{"x":1},"constructor":2}',
  '[1.0,1e2,1E+2,0.000001,1e-7,123456789012345680000,1e21,1e400,-1e400,-0,0.1,100,1.10,9007199254740993]',
  '"\\u00e9\\u2028\\u2029\\ud83d\\ude00"', '"\\b\\f\\n\\r\\t\\u0000\\u001f\\u007f"', '"<script>&amp;</script>"', '"\\/\\\\\\""',
  '{"nested":{"z":[{"y":null,"x":[true,false]}]}}', ' [ 1 , { "a" : "b" } ] ', 'null', 'true', '0', '""', '{}', '[]'
];
const stringify = jsonTexts.map(json => ({ json, out: JSON.stringify(JSON.parse(json)) }));

fs.writeFileSync(path.join(here, 'ts-logging.json'), JSON.stringify({ toolResults, toolCalls, clientTypes, redactions, stringify }, null, 2) + '\n');
console.log(`recorded ${toolResults.length} results, ${toolCalls.length} calls, ${clientTypes.length} user agents, ${redactions.length} redactions, ${stringify.length} JSON texts`);
