#!/usr/bin/env node
// Run a script of steps through the TypeScript tool handlers (the built ones in dist/) in this one
// process and write one JSON line per step. The handlers see recorded upstream data and a fake clock:
// nothing here touches the network or depends on real time passing.
//
//   node internal/difftest/oracle/run.mjs <scriptFile> <outFile>
//
// Script steps (JSON lines; a .gz name is read/written gzipped):
//   {"op":"corpus","name":"A"}                 fetch() now answers from testdata/corpus/A. The first
//                                              corpus step (which must come before any other step
//                                              except notes) also sets the clock to that corpus's
//                                              capture time.
//   {"op":"advance","ms":31000}                move the clock forward; timers that come due fire in
//                                              order, each at its own time, and their async work settles.
//   {"op":"call","tool":"next_trains","args":{...}}   call the handler.
//   {"op":"logs"}                              report console output since the previous logs step.
//   {"op":"note","text":"..."}                 a comment for people reading the script; does nothing.
//
// Output lines mirror the steps by index:
//   {"i":0,"op":"corpus","name":"A","now":<ms>}
//   {"i":1,"op":"call","tool":"...","text":"<content[0].text>","isError":false,"fetched":["feed:ace",...]}
//       or {"i":1,"op":"call","tool":"...","threw":"<message>"} when the handler rejected
//   {"i":2,"op":"advance","ms":31000,"now":<ms>,"timersFired":1,"fetched":[...]}
//   {"i":3,"op":"logs","lines":[{"stream":"info","text":"{\"event\":\"feed_drop_detected\",...}"}]}
// "fetched" lists the upstream requests made during the step (keys from the corpus meta.json, sorted);
// it is left out when there were none.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import util from 'node:util';
import { pathToFileURL } from 'node:url';
import { REPO, UPSTREAM, loadCorpus, readJsonl, writeJsonl } from './lib.mjs';

const [scriptFile, outFile] = process.argv.slice(2);
if (!scriptFile || !outFile) {
  console.error('usage: run.mjs <scriptFile> <outFile>');
  process.exit(2);
}
const say = text => process.stderr.write(`${text}\n`);
const fail = text => { say(`run.mjs: ${text}`); process.exit(1); };

const steps = readJsonl(path.resolve(scriptFile));
const firstStep = steps.find(step => step.op !== 'note');
if (firstStep?.op !== 'corpus') fail('the first step must be {"op":"corpus","name":...}: it sets the clock');
const corpora = new Map();
for (const step of steps) {
  if (step.op === 'corpus' && !corpora.has(step.name)) corpora.set(step.name, loadCorpus(step.name));
}
const outPath = path.resolve(outFile);
const keyOfUrl = new Map(UPSTREAM.map(u => [u.url, u.key]));

// --- Working directory: the server resolves cache/ and src/schemas against process.cwd() ---------
const work = fs.mkdtempSync(path.join(os.tmpdir(), 'difftest-oracle-'));
fs.mkdirSync(path.join(work, 'cache'));
fs.mkdirSync(path.join(work, 'src'));
fs.symlinkSync(path.join(REPO, 'src/schemas'), path.join(work, 'src/schemas'), 'dir');
process.chdir(work);

// --- Fakes, installed before any server module is imported --------------------------------------
const real = { Date, setTimeout, clearTimeout, setImmediate, console: { ...console } };
const clock = { now: corpora.get(firstStep.name).capturedAt };
let activity = 0; // bumped whenever server code visibly runs; used to tell when async work has settled

function FakeDate(...args) {
  activity++;
  if (!new.target) return new real.Date(clock.now).toString();
  return args.length === 0 ? new real.Date(clock.now) : new real.Date(...args);
}
FakeDate.prototype = real.Date.prototype;
FakeDate.now = () => { activity++; return clock.now; };
FakeDate.UTC = real.Date.UTC;
FakeDate.parse = real.Date.parse;
globalThis.Date = FakeDate;

const timers = new Map();
let timerSeq = 0;
let passthroughTimers = 0;
class FakeTimer {
  constructor(callback, delay, args, repeat) {
    this.id = ++timerSeq;
    this.order = this.id;
    this.callback = callback;
    this.args = args;
    this.delay = delay;
    this.repeat = repeat;
    this.at = clock.now + delay;
  }
  ref() { return this; }
  unref() { return this; }
  hasRef() { return true; }
  refresh() {
    if (timers.has(this.id)) { this.at = clock.now + this.delay; this.order = ++timerSeq; }
    return this;
  }
  close() { timers.delete(this.id); return this; }
  [Symbol.toPrimitive]() { return this.id; }
}
function schedule(callback, delay, args, repeat) {
  if (typeof callback !== 'function') throw new TypeError('The "callback" argument must be of type function');
  activity++;
  const ms = Number(delay);
  if (!repeat && !(ms >= 1)) {
    // "As soon as possible" (protobufjs defers with setTimeout(fn)); not a wait on the clock.
    passthroughTimers++;
    return real.setImmediate(callback, ...args);
  }
  const timer = new FakeTimer(callback, ms >= 1 && ms <= 2147483647 ? ms : 1, args, repeat);
  timers.set(timer.id, timer);
  return timer;
}
const cancel = timer => {
  if (timer instanceof FakeTimer) timers.delete(timer.id);
  else if (typeof timer === 'number' || typeof timer === 'string') timers.delete(Number(timer));
  else if (timer != null) clearImmediate(timer);
};
globalThis.setTimeout = (callback, delay, ...args) => schedule(callback, delay, args, false);
globalThis.setInterval = (callback, delay, ...args) => schedule(callback, delay, args, true);
globalThis.clearTimeout = cancel;
globalThis.clearInterval = cancel;
AbortSignal.timeout = ms => {
  const controller = new AbortController();
  schedule(() => controller.abort(new DOMException('The operation was aborted due to timeout', 'TimeoutError')), ms, [], false);
  return controller.signal;
};

let active = null;
let fetched = [];
const fetchCounts = {};
globalThis.fetch = async (input, init) => {
  activity++;
  const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
  const hit = active?.get(url);
  if (!hit) fail(`step ${current}: fetch of a URL that is not in corpus ${active?.name}: ${url}`);
  const key = keyOfUrl.get(url) ?? url;
  fetched.push(key);
  fetchCounts[key] = (fetchCounts[key] ?? 0) + 1;
  if (init?.signal?.aborted) throw init.signal.reason;
  return new Response(hit.body, {
    status: hit.status, statusText: hit.statusText,
    headers: hit.contentType ? { 'content-type': hit.contentType } : {}
  });
};

let logs = [];
for (const stream of ['log', 'info', 'warn', 'error', 'debug']) {
  console[stream] = (...args) => { activity++; logs.push({ stream, text: util.format(...args) }); };
}

process.on('unhandledRejection', reason => fail(`step ${current}: unhandled rejection: ${reason?.stack ?? reason}`));
process.on('uncaughtException', error => fail(`step ${current}: uncaught exception: ${error?.stack ?? error}`));

// --- The server ---------------------------------------------------------------------------------
let current = -1;
const h = await import(pathToFileURL(path.join(REPO, 'dist/src/handlers/toolHandlers.js')).href);
const handlers = {
  find_station: h.handleFindStation,
  next_trains: h.handleNextTrains,
  service_status: h.handleServiceStatus,
  subway_alerts: h.handleSubwayAlerts,
  station_transfers: h.handleStationTransfers,
  nearest_station: h.handleNearestStation,
  service_disruptions: h.handleServiceDisruptions,
  elevator_and_escalator_status: h.handleElevatorEscalatorStatus
};

/** Wait until promise chains, immediates and file reads started by server code have run dry. */
async function settle() {
  const busy = () => process.getActiveResourcesInfo().some(name => name.startsWith('FSReq') || name === 'ZLIB');
  for (let quiet = 0; quiet < 4;) {
    const before = activity;
    await new Promise(resolve => real.setImmediate(resolve));
    quiet = activity === before && !busy() ? quiet + 1 : 0;
  }
}

async function advance(ms) {
  if (!(Number.isFinite(ms) && ms >= 0)) fail(`step ${current}: advance needs a non-negative "ms"`);
  const target = clock.now + ms;
  let fired = 0;
  for (;;) {
    let next = null;
    for (const timer of timers.values()) {
      if (timer.at <= target && (!next || timer.at < next.at || (timer.at === next.at && timer.order < next.order))) next = timer;
    }
    if (!next) break;
    clock.now = Math.max(clock.now, next.at);
    if (next.repeat) { next.at += next.delay; next.order = ++timerSeq; } else timers.delete(next.id);
    fired++;
    next.callback(...next.args);
    await settle();
  }
  clock.now = target;
  await settle();
  return fired;
}

const takeFetched = () => {
  const list = fetched.sort();
  fetched = [];
  return list.length > 0 ? { fetched: list } : {};
};

const started = real.Date.now();
const out = [];
const counts = { call: 0, threw: 0, isError: 0 };
for (current = 0; current < steps.length; current++) {
  const step = steps[current];
  const i = current;
  if (step.op === 'note') {
    out.push({ i, op: 'note' });
  } else if (step.op === 'corpus') {
    active = corpora.get(step.name);
    out.push({ i, op: 'corpus', name: step.name, now: clock.now });
  } else if (step.op === 'advance') {
    const timersFired = await advance(step.ms);
    out.push({ i, op: 'advance', ms: step.ms, now: clock.now, timersFired, ...takeFetched() });
  } else if (step.op === 'call') {
    const handler = handlers[step.tool];
    if (!handler) fail(`step ${i}: unknown tool ${step.tool}`);
    const before = clock.now;
    let result;
    try {
      const response = await handler(step.args);
      result = { text: response.content[0].text, isError: response.isError === true };
      if (typeof result.text !== 'string') fail(`step ${i}: handler returned non-text content`);
      if (result.isError) counts.isError++;
    } catch (error) {
      result = { threw: String(error?.message ?? error) };
      counts.threw++;
    }
    await settle();
    if (clock.now !== before) fail(`step ${i}: the clock moved during a call`);
    counts.call++;
    out.push({ i, op: 'call', tool: step.tool, ...result, ...takeFetched() });
  } else if (step.op === 'logs') {
    out.push({ i, op: 'logs', lines: logs });
    logs = [];
  } else {
    fail(`step ${i}: unknown op ${JSON.stringify(step.op)}`);
  }
}

process.chdir(REPO);
fs.rmSync(work, { recursive: true, force: true });
const bytes = writeJsonl(outPath, out);
say(`${path.basename(scriptFile)}: ${steps.length} steps, ${counts.call} calls (${counts.isError} isError, ${counts.threw} threw), ` +
  `${Math.round((real.Date.now() - started) / 100) / 10}s, ${bytes} bytes -> ${path.relative(REPO, outPath)}`);
say(`  upstream requests: ${Object.entries(fetchCounts).sort().map(([k, n]) => `${k}=${n}`).join(' ') || 'none'}` +
  `${passthroughTimers ? `; ${passthroughTimers} zero-delay timers ran immediately` : ''}; ${timers.size} timer(s) still pending`);
process.exit(0);
