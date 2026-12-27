#!/usr/bin/env node
// What a script actually exercised, read from the oracle's own answers.
//
//   node internal/difftest/oracle/stats.mjs <scriptFile> <expectedFile> [--tags]
//
// Per tool: how many answers were success / error / ambiguous / empty, and for next_trains how many
// had arrivals, destinations reached, positions and so on. --tags adds one line per call tag.
// A category that is nearly all errors or all empty means the generator is weak there.
import { readJsonl } from './lib.mjs';

const argv = process.argv.slice(2);
const showTags = argv.includes('--tags');
const [scriptFile, expectedFile] = argv.filter(a => !a.startsWith('--'));
if (!scriptFile || !expectedFile) {
  console.error('usage: stats.mjs <scriptFile> <expectedFile> [--tags]');
  process.exit(2);
}
const script = readJsonl(scriptFile), expected = readJsonl(expectedFile);
if (script.length !== expected.length) throw new Error(`script has ${script.length} steps, expected output ${expected.length}`);

const bump = (table, key, by = 1) => { table[key] = (table[key] ?? 0) + by; };
const tools = {};
const tags = {};
const NOTE_KINDS = [
  ['direction: nothing matches, all shown', /showing all directions\./],
  ['direction: none at this station now', /at this station right now\./],
  ['line is not a daytime line here', /isn't a daytime line at/],
  ['no train also stops at destination', /^None of the upcoming|\. None of the upcoming| None of the upcoming/],
  ['no trains reported', /trains are currently reported by the MTA for this station/],
  ['destination fits several stations', /different stations these trains stop at/],
  ['first to leave is not first to arrive', /The first train to leave is not the first to arrive/],
  ['stale feeds included', /Some MTA feeds are unavailable/]
];

/** "ok" (something came back), "empty" (a valid answer with nothing in it), "ambiguous", "error" or "threw". */
function outcome(tool, out, payload) {
  if (out.threw !== undefined) return 'threw';
  if (!payload || payload.status === 'error') return 'error';
  const data = payload.data;
  if (data?.ambiguous) return 'ambiguous';
  switch (tool) {
    case 'next_trains': return data.count > 0 ? 'ok' : 'empty';
    case 'find_station': return data.stationsFound > 0 ? 'ok' : 'empty';
    case 'station_transfers': return data.connections.length > 0 ? 'ok' : 'empty';
    case 'nearest_station': return data.length > 0 ? 'ok' : 'empty';
    case 'service_status': return 'ok';
    case 'subway_alerts': return data.total > 0 ? 'ok' : 'empty';
    case 'service_disruptions': return data.counts.total > 0 ? 'ok' : 'empty';
    case 'elevator_and_escalator_status': return data.total > 0 || data.equipmentListed?.length > 0 ? 'ok' : 'empty';
    default: return 'ok';
  }
}

let invalid = 0;
for (let i = 0; i < script.length; i++) {
  const step = script[i], out = expected[i];
  if (step.op !== out.op || out.i !== i) throw new Error(`step ${i}: script and expected output do not line up`);
  if (step.op !== 'call') continue;
  if (step.valid === false) invalid++;
  const t = (tools[step.tool] ??= { calls: 0, outcomes: {}, detail: {} });
  t.calls++;
  let payload = null;
  if (out.text !== undefined) {
    try { payload = JSON.parse(out.text); } catch { bump(t.detail, 'text is not JSON'); }
  }
  const result = outcome(step.tool, out, payload);
  bump(t.outcomes, result);
  if (out.isError) bump(t.detail, 'isError');
  const tag = (tags[`${step.tool}  ${step.tag ?? '-'}`] ??= {});
  bump(tag, 'calls');
  bump(tag, result);

  const data = payload?.data;
  const args = step.args ?? {};
  if (!data || payload.status === 'error') {
    if (payload) bump(t.detail, `error: ${payload.message.replace(/"[^"]*"/g, '"…"').replace(/\d+/g, 'N').slice(0, 70)}`);
    continue;
  }
  if (step.tool === 'next_trains' && !data.ambiguous) {
    const d = t.detail;
    const arrivals = data.arrivals ?? [];
    const wantsTo = Boolean((args.to ?? '').trim?.() || (args.to_stop_id ?? '').trim?.());
    if (wantsTo) {
      bump(d, 'with to/to_stop_id');
      if (arrivals.length > 0) bump(d, 'with to: trains found');
      if ((data.to?.stations?.length ?? 0) > 1) bump(d, 'with to: several stations in to.stations');
      if (arrivals.some(a => a.to?.arrivalTime)) bump(d, 'with to: arrival time at destination');
      if (arrivals.some(a => a.to && !a.to.arrivalTime)) bump(d, 'with to: reached without a time');
    }
    if (arrivals.some(a => a.position)) bump(d, 'answers with a position');
    if (arrivals.some(a => a.stopsAway !== undefined)) bump(d, 'answers with stopsAway');
    if (arrivals.some(a => a.position && a.stopsAway === undefined)) bump(d, 'position without stopsAway');
    if (arrivals.some(a => a.confirmed)) bump(d, 'answers with a confirmed train');
    if (arrivals.some(a => !a.confirmed)) bump(d, 'answers with an unconfirmed train');
    if (arrivals.some(a => a.express)) bump(d, 'answers with an express (6X/7X/FX)');
    if (arrivals.some(a => a.routeId)) bump(d, 'answers with routeId (S/SIR)');
    if (arrivals.some(a => a.destinationBorough === null)) bump(d, 'answers with destinationBorough null');
    for (const a of arrivals) if (a.position) bump(d, `position.${a.position.status}`);
    bump(d, 'arrivals listed', arrivals.length);
    if (data.unavailableFeeds) bump(d, 'unavailableFeeds');
    if (data.staleFeeds) bump(d, 'staleFeeds');
    if (data.note) {
      bump(d, 'with a note');
      for (const [kind, pattern] of NOTE_KINDS) if (pattern.test(data.note)) bump(d, `note: ${kind}`);
    }
    if (args.direction?.trim?.()) bump(d, arrivals.length > 0 ? 'with direction: trains listed' : 'with direction: none listed');
    if (args.line?.trim?.()) bump(d, arrivals.length > 0 ? 'with line: trains listed' : 'with line: none listed');
  }
  if (step.tool === 'find_station') {
    bump(t.detail, data.stationsFound === 1 ? 'one station' : 'several stations');
    for (const s of data.stations) bump(t.detail, `matchType ${s.matchType}`);
  }
  if (step.tool === 'nearest_station') {
    if (/The closest is/.test(payload.message)) bump(t.detail, 'hint: closest station named');
    if (/check the coordinates/.test(payload.message)) bump(t.detail, 'hint: check the coordinates');
    if (data.some(s => s.accessibility === 'partial')) bump(t.detail, 'lists a partly accessible complex');
  }
  if (step.tool === 'service_status') {
    if (data.servicePattern !== undefined) bump(t.detail, 'no trains: servicePattern');
    if (data.note) bump(t.detail, 'with a note');
    if (data.activeTrips > 0) bump(t.detail, 'activeTrips > 0');
    if (data.activeAlerts > 3) bump(t.detail, 'more than 3 alerts');
    if (data.unavailableFeeds.length) bump(t.detail, 'unavailableFeeds');
    if (data.staleFeeds.length) bump(t.detail, 'staleFeeds');
  }
  if (step.tool === 'subway_alerts') {
    if (data.total > data.returned) bump(t.detail, 'more than 15 (capped)');
    if (data.alerts.some(a => !a.isActive)) bump(t.detail, 'includes upcoming alerts');
    if (data.alerts.some(a => a.activePeriod === null)) bump(t.detail, 'alert without a period');
    for (const a of data.alerts) { bump(t.detail, `severity ${a.severity}`); bump(t.detail, `category ${a.category}`); }
  }
  if (step.tool === 'service_disruptions') {
    bump(t.detail, `systemStatus ${data.systemStatus}`);
    if (data.descriptionsShortened) bump(t.detail, 'descriptionsShortened');
    if ('trainsRunning' in data) bump(t.detail, `trainsRunning ${data.trainsRunning === null ? 'null' : data.trainsRunning === 0 ? '0' : '> 0'}`);
    if (data.servicePattern) bump(t.detail, 'servicePattern');
    if (data.serviceNote) bump(t.detail, 'serviceNote');
    if (data.disruptions.some(x => x.affectedStations.length > 0)) bump(t.detail, 'with affectedStations');
  }
  if (step.tool === 'elevator_and_escalator_status') {
    if (data.total > data.returned) bump(t.detail, 'more than 25 (capped)');
    if (data.equipmentListed) bump(t.detail, data.equipmentListed.length > 0 ? 'equipmentListed non-empty' : 'equipmentListed empty');
    if (data.outages.some(o => o.alternativeRoute)) bump(t.detail, 'with alternativeRoute');
    if (data.outages.some(o => o.status === 'Upcoming Work')) bump(t.detail, 'with upcoming work');
    if (data.outages.some(o => o.estimatedReturn === null)) bump(t.detail, 'estimatedReturn null');
  }
}

const calls = Object.values(tools).reduce((n, t) => n + t.calls, 0);
console.log(`${scriptFile}: ${script.length} steps, ${calls} calls, ${invalid} with arguments the MCP schema rejects`);
const order = ['ok', 'empty', 'ambiguous', 'error', 'threw'];
for (const [tool, t] of Object.entries(tools)) {
  console.log(`\n${tool}: ${t.calls} calls — ${order.filter(k => t.outcomes[k]).map(k => `${k} ${t.outcomes[k]}`).join(', ')}`);
  for (const [key, n] of Object.entries(t.detail).sort(([a], [b]) => a.localeCompare(b))) console.log(`    ${String(n).padStart(6)}  ${key}`);
}
if (showTags) {
  console.log('\nby tag (calls: ok / empty / ambiguous / error / threw)');
  for (const [tag, t] of Object.entries(tags)) {
    console.log(`  ${tag.padEnd(52)} ${String(t.calls).padStart(5)}: ${order.map(k => t[k] ?? 0).join(' / ')}`);
  }
}
