// Records what the TypeScript server answers at the MCP/HTTP level, as golden
// files for the Go port (internal/server). Each case is written to
// ts-protocol/<name>.json with the exact request, the server's answer, and what
// the server logged for it (the request's "wide event" and its [Tool] lines).
//
// Usage, from the repo root, with the TypeScript server built (npm run build):
//   node internal/server/testdata/record-ts.mjs
//
// The script starts three TypeScript servers itself (ports 39301-39303, or
// three ports from a base port given as the first argument) and stops them by
// PID when it is done. Three, because the server allows 100 requests a minute
// per client: each group of cases stays under that, and the rate-limit case
// needs a counter that starts at zero.
//
// It also writes ../protocol.json, the file the Go server embeds: the tools,
// prompts and resources exactly as the TypeScript server lists them.

import http from 'node:http';
import zlib from 'node:zlib';
import fs from 'node:fs';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(here, '..', '..', '..');
const outDir = path.join(here, 'ts-protocol');
const basePort = Number(process.argv[2] ?? 39301);
if (!fs.existsSync(path.join(repoRoot, 'dist', 'src', 'server.js'))) {
  console.error('dist/src/server.js not found: run "npm run build" first');
  process.exit(2);
}

const isEvent = line => line.startsWith('{"requestId"');

// Starts one TypeScript server and collects every line it logs.
async function startServer(port) {
  const child = spawn(process.execPath, ['dist/src/server.js'], {
    cwd: repoRoot, env: { ...process.env, PORT: String(port) }, stdio: ['ignore', 'pipe', 'pipe']
  });
  // events: request events logged; expected: requests sent that log one.
  const server = { url: `http://127.0.0.1:${port}`, lines: [], child, events: 0, expected: 0 };
  for (const stream of [child.stdout, child.stderr]) {
    // Split on "\n" only: node:readline also breaks lines at U+2028, which
    // JSON.stringify writes as it is.
    let pending = '';
    stream.setEncoding('utf8');
    stream.on('data', chunk => {
      const parts = (pending + chunk).split('\n');
      pending = parts.pop();
      for (const line of parts) {
        server.lines.push(line);
        if (isEvent(line)) server.events++;
      }
    });
  }
  await waitFor(() => server.lines.some(l => l.includes('"event":"server_start"')), 10000, `server on port ${port} did not start`);
  return server;
}

async function waitFor(condition, timeoutMs, message) {
  const deadline = Date.now() + timeoutMs;
  while (!condition()) {
    if (Date.now() > deadline) throw new Error(message);
    await new Promise(resolve => setTimeout(resolve, 5));
  }
}

const servers = [];
for (let i = 0; i < 3; i++) servers.push(await startServer(basePort + i));
const [base, httpBase, rateBase] = servers;
const stopServers = () => { for (const s of servers) s.child.kill('SIGTERM'); };
process.on('exit', stopServers);

fs.rmSync(outDir, { recursive: true, force: true });
fs.mkdirSync(outDir, { recursive: true });

const KEEP_HEADERS = [
  'content-type', 'allow', 'mcp-session-id', 'retry-after',
  'access-control-allow-origin', 'access-control-allow-methods',
  'access-control-allow-headers', 'access-control-expose-headers',
  'ratelimit', 'ratelimit-policy', 'cache-control'
];
const JSON_HEADERS = { 'Content-Type': 'application/json', Accept: 'application/json, text/event-stream' };
const FIXED_SESSION = '00000000-0000-4000-8000-000000000000';
const UNKNOWN_SESSION = '11111111-2222-4333-8444-555555555555';

// Sends a request and waits until the server has logged it (the event is
// written when the response is finished, which can be after the client has it).
async function send(server, request) {
  const res = await sendRaw(server, request);
  if (request.method !== 'OPTIONS') { // preflights are not logged
    server.expected++;
    await waitFor(() => server.events >= server.expected, 5000, `no request event logged for ${request.method} ${request.path}`);
  }
  return res;
}

function sendRaw(server, { method, path: p, headers = {}, body }) {
  return new Promise((resolve, reject) => {
    // `path` is passed as written (new URL() would normalize it).
    const { hostname, port } = new URL(server.url);
    const req = http.request({ hostname, port, method, path: p, headers, agent: false }, res => {
      const chunks = [];
      res.on('data', c => chunks.push(c));
      res.on('end', () => resolve({ status: res.statusCode, headers: res.headers, body: Buffer.concat(chunks) }));
    });
    req.on('error', reject);
    if (body !== undefined) req.write(body);
    req.end();
  });
}

// A request body is described so the Go test can rebuild it byte for byte:
//   body        JSON value, sent as JSON.stringify(body)
//   bodyText    raw text
//   bodyBase64  raw bytes
//   bodyGen     { prefix, fill, count, suffix }: prefix + fill.repeat(count) + suffix
function bodyBytes(request) {
  if ('body' in request) return Buffer.from(JSON.stringify(request.body));
  if ('bodyText' in request) return Buffer.from(request.bodyText);
  if ('bodyBase64' in request) return Buffer.from(request.bodyBase64, 'base64');
  if ('bodyGen' in request) {
    const g = request.bodyGen;
    return Buffer.from(g.prefix + g.fill.repeat(g.count) + g.suffix);
  }
  return undefined;
}

const MAX_STORED_BODY = 64 * 1024;
const largeBodies = new Map(); // response text -> name of the case that stored it
let recorded = 0;

// Sends one request and stores the exchange. Requests are sent one at a time,
// so what the server logs until the request's own event belongs to it.
async function record(name, request, { server, note, sessionId } = {}) {
  const sent = bodyBytes(request);
  const mark = server.lines.length;
  const res = await send(server, { method: request.method, path: request.path, headers: request.headers, body: sent });
  const headers = {};
  for (const h of KEEP_HEADERS) if (res.headers[h] !== undefined) headers[h] = res.headers[h];
  const response = { status: res.status, headers, bodyBytes: res.body.length };
  const text = res.body.toString('utf8');
  if (res.body.length > MAX_STORED_BODY) {
    // Too large to keep (the TypeScript server echoes bad input): keep the start.
    response.bodyTruncated = text.slice(0, 600);
  } else if (text !== '') {
    try { response.body = JSON.parse(text); } catch { response.bodyText = text; }
    // A large answer already stored for another case is not stored twice.
    if (response.body !== undefined && text.length > 4096) {
      if (largeBodies.has(text)) {
        delete response.body;
        response.bodySameAs = largeBodies.get(text);
      } else {
        largeBodies.set(text, name);
      }
    }
  }

  // The log: preflights are not logged; everything else gets one event.
  const log = { event: null, toolLines: [] };
  if (request.method !== 'OPTIONS') {
    const logged = server.lines.slice(mark);
    const sessionIds = [sessionId, res.headers['mcp-session-id']].filter(Boolean);
    // Random per request or per run: request id, time, duration, session.
    log.event = logged.find(isEvent)
      .replace(/"requestId":"[0-9a-f]{8}"/, '"requestId":"00000000"')
      .replace(/"timestamp":"[^"]+"/, '"timestamp":"2000-01-01T00:00:00.000Z"')
      .replace(/"durationMs":\d+/, '"durationMs":0')
      .replace(/"activeSessions":\d+/, '"activeSessions":0');
    for (const id of sessionIds) log.event = log.event.split(`"sessionId":"${id.slice(0, 8)}"`).join('"sessionId":"00000000"');
    if (log.event.length > MAX_STORED_BODY) log.event = log.event.slice(0, 600);
    log.toolLines = logged.filter(line => line.startsWith('[Tool]'));
  }

  const stored = { name, ...(note ? { note } : {}), request: { ...request, ...(sent ? { bodyBytes: sent.length } : {}) }, response, log };
  // Session IDs are random; keep the files stable between recordings.
  let out = JSON.stringify(stored, null, 2);
  for (const id of [sessionId, res.headers['mcp-session-id']]) {
    if (id) out = out.split(id).join(FIXED_SESSION);
  }
  fs.writeFileSync(path.join(outDir, `${name}.json`), out + '\n');
  recorded++;
  return { ...res, json: response.body };
}

const rpc = (id, method, params) => ({ jsonrpc: '2.0', id, method, ...(params !== undefined ? { params } : {}) });
const initBody = (version) => rpc(1, 'initialize', { protocolVersion: version, capabilities: {}, clientInfo: { name: 'golden-recorder', version: '1.0' } });
const VERSION = '2025-06-18';

// Opens a session the way an existing client has one, and returns helpers bound to it.
async function session(server) {
  const res = await send(server, { method: 'POST', path: '/mcp', headers: JSON_HEADERS, body: Buffer.from(JSON.stringify(initBody(VERSION))) });
  const sid = res.headers['mcp-session-id'];
  if (!sid) throw new Error(`no session from initialize: ${res.status} ${res.body}`);
  const headers = { ...JSON_HEADERS, 'mcp-session-id': sid, 'mcp-protocol-version': VERSION };
  await send(server, { method: 'POST', path: '/mcp', headers, body: Buffer.from(JSON.stringify({ jsonrpc: '2.0', method: 'notifications/initialized' })) });
  const rec = (name, request, opts = {}) => record(name, request, { server, sessionId: sid, ...opts });
  const post = (name, body, opts = {}) => rec(name, { method: 'POST', path: '/mcp', headers: opts.headers ?? headers, body }, opts);
  const call = (name, tool, args, opts) => post(name, rpc(2, 'tools/call', { name: tool, ...(args !== undefined ? { arguments: args } : {}) }), opts);
  return { sid, headers, rec, post, call };
}

// =====================================================================
// Server 1: protocol, tools, prompts, resources
// =====================================================================
for (const v of ['2024-11-05', '2025-03-26', '2025-06-18', '2025-11-25', '2026-07-28', '1999-01-01']) {
  await record(`initialize-${v}`, { method: 'POST', path: '/mcp', headers: JSON_HEADERS, body: initBody(v) }, { server: base });
}

const s1 = await session(base);
const { post, call } = s1;

await post('notification-initialized', { jsonrpc: '2.0', method: 'notifications/initialized' });
await post('ping', rpc(2, 'ping'));
const tools = await post('tools-list', rpc(2, 'tools/list'));
const prompts = await post('prompts-list', rpc(2, 'prompts/list'));
const resources = await post('resources-list', rpc(2, 'resources/list'));
await post('resources-templates-list', rpc(2, 'resources/templates/list'));
await post('tools-list-cursor', rpc(2, 'tools/list', { cursor: 'abc' }));
await post('tools-list-no-protocol-header', rpc(2, 'tools/list'), { headers: { ...JSON_HEADERS, 'mcp-session-id': s1.sid } });
await post('unknown-method', rpc(2, 'does/not/exist'));
await post('unknown-notification', { jsonrpc: '2.0', method: 'notifications/does-not-exist' });
await post('logging-set-level', rpc(2, 'logging/setLevel', { level: 'info' }));
await post('resources-subscribe', rpc(2, 'resources/subscribe', { uri: 'subway://lines' }));
await post('completion-complete', rpc(2, 'completion/complete', { ref: { type: 'ref/prompt', name: 'check_train_arrivals' }, argument: { name: 'station', value: 'un' } }));
await post('request-id-string', rpc('abc', 'ping'));
await post('request-id-zero', rpc(0, 'ping'));
await post('batch-ping', [rpc(1, 'ping'), rpc(2, 'ping')]);
await post('not-jsonrpc-object', { hello: 'world' });

// ---- tools/call ----
await call('call-find-station', 'find_station', { query: 'union square' });
await call('call-find-station-tool-error', 'find_station', { query: '' }, { note: 'the handler answers status:"error", flagged isError' });
await call('call-nearest-station', 'nearest_station', { lat: 40.735912345, lon: -73.990612345, limit: 2 });
await call('call-station-transfers-stop-id', 'station_transfers', { stop_id: '635N' });
await call('call-next-trains', 'next_trains', { station: 'times square', line: '1', limit: 3 });
await call('call-next-trains-ambiguous', 'next_trains', { station: '23 st' });
await call('call-subway-alerts', 'subway_alerts', { severity: 'MAJOR' });
await call('call-service-disruptions', 'service_disruptions', { line: 'L' });
await call('call-elevator-status', 'elevator_and_escalator_status', { station: 'union square', outage_type: 'all' });
await call('call-unknown-tool', 'no_such_tool', {});
await call('call-wrong-type', 'find_station', { query: 123 });
await call('call-missing-required', 'find_station', {});
await call('call-no-arguments', 'find_station', undefined);
await call('call-no-arguments-all-optional', 'service_status', undefined);
await call('call-null-arguments', 'service_status', null);
await call('call-array-arguments', 'service_status', []);
await call('call-string-arguments', 'service_status', 'L');
await call('call-over-max', 'nearest_station', { lat: 400, lon: -74 });
await call('call-under-min', 'nearest_station', { lat: 40.7, lon: -181 });
await call('call-over-max-length', 'next_trains', { station: 'union square', to: 'x'.repeat(101) });
await call('call-at-max-length', 'next_trains', { stop_id: '635', to_stop_id: 'x'.repeat(10) });
await call('call-bad-enum', 'subway_alerts', { severity: 'TERRIBLE' });
await call('call-enum-wrong-type', 'subway_alerts', { severity: 5 });
await call('call-wrong-boolean', 'subway_alerts', { active_only: 'yes' });
await call('call-wrong-array-item', 'nearest_station', { lat: 40.7, lon: -74, service_filter: ['A', 7] });
await call('call-wrong-array', 'nearest_station', { lat: 40.7, lon: -74, service_filter: 'A' });
await call('call-null-optional', 'service_status', { line: null });
await call('call-extra-key', 'service_status', { line: 'L', bogus: true }, { note: 'unknown keys are dropped, not rejected' });
await call('call-number-as-string', 'next_trains', { station: 'union square', limit: '3' });
await call('call-two-errors', 'nearest_station', { lat: 'x', lon: 500, limit: '3' });
await post('call-no-params', rpc(2, 'tools/call'));
await post('call-no-name', rpc(2, 'tools/call', { arguments: {} }));
await s1.rec('call-huge-over-max-length', {
  method: 'POST', path: '/mcp', headers: s1.headers,
  bodyGen: { prefix: '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"next_trains","arguments":{"station":"union square","to":"', fill: 'x', count: 90000, suffix: '"}}}' }
}, { note: 'a 90 KB string over maxLength 100' });
await s1.rec('call-huge-bad-enum', {
  method: 'POST', path: '/mcp', headers: s1.headers,
  bodyGen: { prefix: '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"subway_alerts","arguments":{"severity":"', fill: 'x', count: 90000, suffix: '"}}}' }
}, { note: 'a 90 KB string where an enum is expected: the answer repeats it' });
await s1.rec('call-huge-bad-array', {
  method: 'POST', path: '/mcp', headers: s1.headers,
  bodyGen: { prefix: '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"nearest_station","arguments":{"lat":40.7,"lon":-74,"service_filter":[', fill: '1,', count: 45000, suffix: '1]}}}' }
}, { note: '45,001 numbers where strings are expected (90 KB): one message per element' });

// ---- prompts ----
const getPrompt = (name, prompt, args) => post(name, rpc(2, 'prompts/get', { name: prompt, ...(args ? { arguments: args } : {}) }));
await getPrompt('prompt-train-arrivals', 'check_train_arrivals', { station: 'Times Sq-42 St' });
await getPrompt('prompt-train-arrivals-missing-argument', 'check_train_arrivals');
await getPrompt('prompt-service-alerts-line', 'check_service_alerts', { line: 'L' });
await getPrompt('prompt-service-alerts-no-argument', 'check_service_alerts');
await getPrompt('prompt-service-alerts-empty-arguments', 'check_service_alerts', {});
await getPrompt('prompt-service-alerts-empty-line', 'check_service_alerts', { line: '' });
await getPrompt('prompt-elevator-status', 'check_elevator_status', { station: '14 St-Union Sq' });
await getPrompt('prompt-elevator-status-missing-argument', 'check_elevator_status', {});
await getPrompt('prompt-extra-argument', 'check_train_arrivals', { station: 'Canal St', other: 'x' });
await getPrompt('prompt-unknown', 'no_such_prompt', {});
await post('prompt-wrong-argument-type', rpc(2, 'prompts/get', { name: 'check_train_arrivals', arguments: { station: 42 } }));

// ---- resources ----
await post('resource-lines', rpc(2, 'resources/read', { uri: 'subway://lines' }));
await post('resource-major-stations', rpc(2, 'resources/read', { uri: 'subway://major-stations' }));
await post('resource-unknown', rpc(2, 'resources/read', { uri: 'subway://nope' }));
await post('resource-no-uri', rpc(2, 'resources/read', {}));

// =====================================================================
// Server 2: the HTTP layer
// =====================================================================
const s2 = await session(httpBase);
const plain = (name, request, opts = {}) => record(name, request, { server: httpBase, ...opts });
const ping = rpc(2, 'ping');

await plain('http-root', { method: 'GET', path: '/', headers: {} });
await plain('http-root-query', { method: 'GET', path: '/?x=1', headers: {} });
await plain('http-head-root', { method: 'HEAD', path: '/', headers: {} });
await plain('http-post-root', { method: 'POST', path: '/', headers: JSON_HEADERS, body: ping });
await plain('http-server-card', { method: 'GET', path: '/.well-known/mcp/server-card.json', headers: {} });
await plain('http-unknown-path', { method: 'GET', path: '/nope', headers: {} });
await plain('http-post-unknown-path', { method: 'POST', path: '/nope', headers: JSON_HEADERS, body: ping });
await plain('http-options-preflight', { method: 'OPTIONS', path: '/mcp', headers: { Origin: 'https://example.com', 'Access-Control-Request-Method': 'POST', 'Access-Control-Request-Headers': 'mcp-protocol-version,x-client-feature' } });
await plain('http-options-no-request-headers', { method: 'OPTIONS', path: '/mcp', headers: {} });
await plain('http-options-unknown-path', { method: 'OPTIONS', path: '/nope', headers: {} });
await plain('http-get-mcp-no-session', { method: 'GET', path: '/mcp', headers: { Accept: 'text/event-stream' } });
await plain('http-get-mcp-unknown-session', { method: 'GET', path: '/mcp', headers: { Accept: 'text/event-stream', 'mcp-session-id': UNKNOWN_SESSION } });
await plain('http-delete-mcp-no-session', { method: 'DELETE', path: '/mcp', headers: {} });
await plain('http-delete-mcp-unknown-session', { method: 'DELETE', path: '/mcp', headers: { 'mcp-session-id': UNKNOWN_SESSION } });
await plain('http-put-mcp', { method: 'PUT', path: '/mcp', headers: JSON_HEADERS, body: ping });
await plain('http-post-unknown-session', { method: 'POST', path: '/mcp', headers: { ...JSON_HEADERS, 'mcp-session-id': UNKNOWN_SESSION }, body: rpc(2, 'tools/list') });
await plain('http-post-inherited-key-session', { method: 'POST', path: '/mcp', headers: { ...JSON_HEADERS, 'mcp-session-id': '__proto__' }, body: rpc(2, 'tools/list') });
await plain('http-post-no-session-tools-list', { method: 'POST', path: '/mcp', headers: JSON_HEADERS, body: rpc(2, 'tools/list') });
await plain('http-post-no-session-tools-call', { method: 'POST', path: '/mcp', headers: JSON_HEADERS, body: rpc(2, 'tools/call', { name: 'find_station', arguments: { query: 'union square' } }) });
await plain('http-post-no-session-ping', { method: 'POST', path: '/mcp', headers: JSON_HEADERS, body: ping });
await plain('http-mcp-trailing-slash', { method: 'POST', path: '/mcp/', headers: s2.headers, body: ping }, { sessionId: s2.sid });
await plain('http-mcp-uppercase', { method: 'POST', path: '/MCP', headers: s2.headers, body: ping }, { sessionId: s2.sid });
await plain('http-mcp-query', { method: 'POST', path: '/mcp?x=1', headers: s2.headers, body: ping }, { sessionId: s2.sid });
await plain('http-mcp-subpath', { method: 'POST', path: '/mcp/extra', headers: s2.headers, body: ping }, { sessionId: s2.sid });
await plain('http-invalid-json', { method: 'POST', path: '/mcp', headers: JSON_HEADERS, bodyText: '{broken' });
await plain('http-empty-body', { method: 'POST', path: '/mcp', headers: JSON_HEADERS, bodyText: '' });
await plain('http-json-scalar-body', { method: 'POST', path: '/mcp', headers: JSON_HEADERS, bodyText: '42' });
await plain('http-oversized-body', { method: 'POST', path: '/mcp', headers: JSON_HEADERS, bodyGen: { prefix: '{"text":"', fill: 'x', count: 110000, suffix: '"}' } });
await plain('http-body-at-limit', { method: 'POST', path: '/mcp', headers: s2.headers, bodyGen: { prefix: '{"jsonrpc":"2.0","id":2,"method":"ping","params":{"_meta":{"pad":"', fill: 'x', count: 102400 - 70, suffix: '"}}}' } }, { sessionId: s2.sid, note: 'exactly 102400 bytes: the largest body express.json accepts' });
await plain('http-body-over-limit-by-one', { method: 'POST', path: '/mcp', headers: s2.headers, bodyGen: { prefix: '{"jsonrpc":"2.0","id":2,"method":"ping","params":{"_meta":{"pad":"', fill: 'x', count: 102400 - 69, suffix: '"}}}' } }, { sessionId: s2.sid, note: '102401 bytes' });
await plain('http-gzip-body', { method: 'POST', path: '/mcp', headers: { ...s2.headers, 'Content-Encoding': 'gzip' }, bodyBase64: zlib.gzipSync(JSON.stringify(ping)).toString('base64') }, { sessionId: s2.sid, note: 'express.json inflates gzip, deflate and br bodies' });
await plain('http-unknown-content-encoding', { method: 'POST', path: '/mcp', headers: { ...s2.headers, 'Content-Encoding': 'compress' }, bodyText: JSON.stringify(ping) }, { sessionId: s2.sid });
await plain('http-identity-content-encoding', { method: 'POST', path: '/mcp', headers: { ...s2.headers, 'Content-Encoding': 'identity' }, bodyText: JSON.stringify(ping) }, { sessionId: s2.sid });
await plain('http-wrong-content-type', { method: 'POST', path: '/mcp', headers: { ...s2.headers, 'Content-Type': 'text/plain' }, bodyText: JSON.stringify(ping) }, { sessionId: s2.sid });
await plain('http-content-type-charset', { method: 'POST', path: '/mcp', headers: { ...s2.headers, 'Content-Type': 'application/json; charset=utf-8' }, bodyText: JSON.stringify(ping) }, { sessionId: s2.sid });
await plain('http-no-accept', { method: 'POST', path: '/mcp', headers: { 'Content-Type': 'application/json', 'mcp-session-id': s2.sid, 'mcp-protocol-version': VERSION }, body: ping }, { sessionId: s2.sid });
await plain('http-accept-json-only', { method: 'POST', path: '/mcp', headers: { ...s2.headers, Accept: 'application/json' }, body: ping }, { sessionId: s2.sid });
await plain('http-accept-any', { method: 'POST', path: '/mcp', headers: { ...s2.headers, Accept: '*/*' }, body: ping }, { sessionId: s2.sid, note: "curl's default Accept" });
await plain('http-bad-protocol-version-header', { method: 'POST', path: '/mcp', headers: { ...s2.headers, 'mcp-protocol-version': '1999-01-01' }, body: ping }, { sessionId: s2.sid });
// Bodies with members of unexpected types: what the request log makes of them.
const odd = (name, body, note) => plain(name, { method: 'POST', path: '/mcp', headers: s2.headers, bodyText: body }, { sessionId: s2.sid, note });
await odd('odd-id-and-method-types', '{"jsonrpc":"2.0","id":false,"method":5,"params":{"name":0,"arguments":[1]}}');
await odd('odd-tool-name-type', '{"jsonrpc":"2.0","id":"x","method":"tools/call","params":{"name":{"a":1},"arguments":{"lat":1,"lon":2}}}', 'the coordinates are only removed for the tool named nearest_station');
await odd('odd-params-string', '{"jsonrpc":"2.0","id":1.5,"method":"ping","params":"abc"}');
await odd('odd-argument-keys', '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"nearest_station","arguments":{"radius":500,"lon":-73.990612345,"b":1,"0":true,"lat":40.735912345,"a":"<&>\u2028"}}}', 'unknown keys are logged with the request, in JavaScript key order, and not passed to the tool');
// What a 2026-07-28 client sends: no session, the version in a header and in _meta.
const meta = { 'io.modelcontextprotocol/protocolVersion': '2026-07-28', 'io.modelcontextprotocol/clientInfo': { name: 'golden-recorder', version: '1.0' }, 'io.modelcontextprotocol/clientCapabilities': {} };
const newHeaders = (method, name) => ({ ...JSON_HEADERS, 'MCP-Protocol-Version': '2026-07-28', 'Mcp-Method': method, ...(name ? { 'Mcp-Name': name } : {}) });
await plain('new-protocol-discover', { method: 'POST', path: '/mcp', headers: newHeaders('server/discover'), body: rpc(1, 'server/discover', { _meta: meta }) });
await plain('new-protocol-tools-list', { method: 'POST', path: '/mcp', headers: newHeaders('tools/list'), body: rpc(1, 'tools/list', { _meta: meta }) });
await plain('new-protocol-tools-call', { method: 'POST', path: '/mcp', headers: newHeaders('tools/call', 'find_station'), body: rpc(1, 'tools/call', { name: 'find_station', arguments: { query: 'union square' }, _meta: meta }) });
await plain('http-delete-session', { method: 'DELETE', path: '/mcp', headers: { 'mcp-session-id': s2.sid } }, { sessionId: s2.sid });
await plain('http-post-deleted-session', { method: 'POST', path: '/mcp', headers: s2.headers, body: rpc(2, 'tools/list') }, { sessionId: s2.sid });

// =====================================================================
// The file the Go server embeds
// =====================================================================
fs.writeFileSync(path.join(here, '..', 'protocol.json'), JSON.stringify({
  tools: tools.json.result.tools,
  prompts: prompts.json.result.prompts,
  resources: resources.json.result.resources
}, null, 2) + '\n');

// =====================================================================
// Server 3: the rate limit, from a counter at zero
// =====================================================================
{
  const request = { method: 'POST', path: '/mcp', headers: JSON_HEADERS, body: rpc(1, 'ping') };
  let last;
  for (let i = 1; i <= 100; i++) {
    last = await send(rateBase, { ...request, body: bodyBytes(request) });
    if (last.status === 429) throw new Error(`429 already at request ${i}`);
    if (i === 1) {
      fs.writeFileSync(path.join(outDir, 'rate-limit-request-1.json'), JSON.stringify({
        name: 'rate-limit-request-1', note: 'first request of a window (the answer is the session error; only the headers matter)',
        request, response: { status: last.status, headers: { ratelimit: last.headers['ratelimit'], 'ratelimit-policy': last.headers['ratelimit-policy'] } }
      }, null, 2) + '\n');
      recorded++;
    }
  }
  fs.writeFileSync(path.join(outDir, 'rate-limit-request-100.json'), JSON.stringify({
    name: 'rate-limit-request-100', note: 'the last request inside the limit',
    request, response: { status: last.status, headers: { ratelimit: last.headers['ratelimit'], 'ratelimit-policy': last.headers['ratelimit-policy'] } }
  }, null, 2) + '\n');
  recorded++;
  await record('rate-limit-request-101', request, { server: rateBase, note: 'request 101 inside one minute from one client' });
  await record('rate-limit-invalid-json', { method: 'POST', path: '/mcp', headers: JSON_HEADERS, bodyText: '{broken' }, { server: rateBase, note: 'over the limit, with a body that does not parse: express.json answers before the limiter runs' });
  await record('rate-limit-options', { method: 'OPTIONS', path: '/mcp', headers: {} }, { server: rateBase, note: 'preflights are answered before the limiter' });
  await record('rate-limit-other-paths', { method: 'GET', path: '/', headers: {} }, { server: rateBase, note: 'only /mcp is limited' });
}

stopServers();
console.log(`recorded ${recorded} files in ${outDir}`);
