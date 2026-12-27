#!/usr/bin/env node
// Rebuild everything the Go tests read, from the recorded corpora:
//   1. the derived fault corpora (only those that do not exist yet),
//   2. the generated scripts (main-<corpus>, express, audit-<corpus>) and the hand-made scenarios,
//      under testdata/scripts/, and the independent audit expectations under testdata/audit/,
//   3. the oracle's answers under testdata/expected/, running every script twice in separate Node
//      processes and refusing to write an answer file unless both runs are byte-identical.
//
//   node internal/difftest/oracle/build.mjs                 everything
//   node internal/difftest/oracle/build.mjs cache aging     only these scripts (as they are on disk)
//
// The oracle runs the built server in dist/. Before anything else the sources are compiled to a
// temporary directory and compared with dist/, so answers are never recorded from a stale build
// (--skip-dist-check turns that off). No network; nothing outside internal/difftest is written.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import zlib from 'node:zlib';
import { spawnSync } from 'node:child_process';
import { ORACLE_DIR, CORPUS_ROOT, SCRIPTS_DIR, EXPECTED_DIR, REPO, sha256 } from './lib.mjs';

/** Recorded corpora that get a generated main script. */
const MAIN = ['A', 'B'];

/** Fault corpora: derive.mjs arguments. Each is created once; delete its directory to rebuild it. */
const DERIVED = {
  'B-partial': ['partial', 'B', 'B-partial', '--feed', '1234567s', '--drop-routes', '3,4'],
  'B-numbered503': ['fault', 'B', 'B-numbered503', '--status', 'feed:1234567s=503'],
  'C-feedfaults': ['fault', 'C', 'C-feedfaults', '--status', 'feed:ace=503', '--empty', 'feed:l', '--garbage', 'feed:g'],
  'C-feeds503': ['fault', 'C', 'C-feeds503', '--status', 'feeds=503'],
  'A-equipment503': ['fault', 'A', 'A-equipment503', '--status', 'equipment=503'],
  'A-json503': ['fault', 'A', 'A-json503', '--status', 'alerts=503', '--status', 'outages=503', '--status', 'equipment=503'],
  'A-jsonshape': ['fault', 'A', 'A-jsonshape', '--body', 'alerts={}', '--body', 'outages={}', '--body', 'equipment={}'],
  'A-jsongarbage': ['fault', 'A', 'A-jsongarbage', '--garbage', 'alerts', '--garbage', 'outages', '--garbage', 'equipment'],
  'A-stations503': ['fault', 'A', 'A-stations503', '--status', 'stations=503'],
  'A-stationsempty': ['fault', 'A', 'A-stationsempty', '--body', 'stations=[]'],
  'A-gtfs404': ['fault', 'A', 'A-gtfs404', '--status', 'gtfs=404'],
  'A-gtfsgarbage': ['fault', 'A', 'A-gtfsgarbage', '--garbage', 'gtfs'],
  // Other real alerts: the four-alert MTA sample the TypeScript tests use (2026-09-23), which has
  // what the recorded day lacks: a "Part Suspended" alert (CRITICAL, SUSPENSIONS).
  'A-alerts-fixture': ['fault', 'A', 'A-alerts-fixture', '--file', 'alerts=src/__fixtures__/subway-alerts.json'],
  // Synthetic: express trains only run on weekday rush hours and the recording is from a Saturday.
  // Every third 6, 7 and F trip (and its vehicle) is relabelled 6X, 7X, FX; nothing else changes.
  'A-express': ['reroute', 'A', 'A-express', '--map', '6=6X,7=7X,F=FX', '--every', '3']
};

/**
 * Corpora that get the independent audit (audit.mjs): what the raw data says about every station,
 * under testdata/audit/, and the script audit-<corpus> with the calls it checks.
 */
const AUDIT = ['A', 'B', 'C', 'A-express'];

/** Generated scripts other than main-<corpus>: script name -> gencalls.mjs arguments after the output file. */
const PROFILES = {
  express: { corpus: 'A-express', file: 'express.jsonl', args: ['--profile', 'express'] }
};

function node(script, args, { quiet = false } = {}) {
  const result = spawnSync(process.execPath, [path.join(ORACLE_DIR, script), ...args], { cwd: REPO, encoding: 'utf8' });
  if (!quiet || result.status !== 0) process.stdout.write(result.stdout + result.stderr);
  if (result.status !== 0) {
    console.error(`build: ${script} ${args.join(' ')} failed with status ${result.status}`);
    process.exit(1);
  }
  return result;
}
const content = file => (file.endsWith('.gz') ? zlib.gunzipSync(fs.readFileSync(file)) : fs.readFileSync(file));

/** dist/ must be what `tsc` makes of src/ right now: the oracle is only as current as its build. */
function checkDist() {
  const out = fs.mkdtempSync(path.join(os.tmpdir(), 'difftest-tsc-'));
  try {
    const tsc = spawnSync(process.execPath, [path.join(REPO, 'node_modules/typescript/bin/tsc'), '--outDir', out], { cwd: REPO, encoding: 'utf8' });
    if (tsc.status !== 0) {
      console.error(`build: could not compile src/ to compare it with dist/ (use --skip-dist-check to go on):\n${tsc.stdout}${tsc.stderr}`);
      process.exit(1);
    }
    const stale = [];
    const walk = dir => {
      for (const entry of fs.readdirSync(path.join(out, dir), { withFileTypes: true })) {
        const rel = path.join(dir, entry.name);
        if (entry.isDirectory()) walk(rel);
        else if (rel.endsWith('.js')) {
          const built = path.join(REPO, 'dist', rel);
          if (!fs.existsSync(built) || !fs.readFileSync(built).equals(fs.readFileSync(path.join(out, rel)))) stale.push(rel);
        }
      }
    };
    walk('src');
    if (stale.length > 0) {
      console.error(`build: dist/ is not a current build of src/ (run npm run build): ${stale.join(', ')}`);
      process.exit(1);
    }
    console.log('dist/ is a current build of src/');
  } finally {
    fs.rmSync(out, { recursive: true, force: true });
  }
}

const argv = process.argv.slice(2);
const only = argv.filter(arg => !arg.startsWith('--'));
if (!argv.includes('--skip-dist-check')) checkDist();
if (only.length === 0) {
  for (const [name, args] of Object.entries(DERIVED)) {
    if (!fs.existsSync(path.join(CORPUS_ROOT, name, 'meta.json'))) node('derive.mjs', args);
  }
  for (const name of MAIN) node('gencalls.mjs', [name, path.join(SCRIPTS_DIR, `main-${name}.jsonl.gz`)]);
  for (const { corpus, file, args } of Object.values(PROFILES)) node('gencalls.mjs', [corpus, path.join(SCRIPTS_DIR, file), ...args]);
  node('audit.mjs', AUDIT);
  node('scenarios.mjs', [SCRIPTS_DIR]);
}

const scripts = fs.readdirSync(SCRIPTS_DIR).filter(f => /\.jsonl(\.gz)?$/.test(f)).sort()
  .filter(f => only.length === 0 || only.includes(f.replace(/\.jsonl(\.gz)?$/, '')));
if (scripts.length === 0) {
  console.error('build: no scripts to run');
  process.exit(1);
}
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'difftest-build-'));
fs.mkdirSync(EXPECTED_DIR, { recursive: true });
let failed = 0;
for (const file of scripts) {
  const name = file.replace(/\.jsonl(\.gz)?$/, '');
  const script = path.join(SCRIPTS_DIR, file);
  const first = path.join(tmp, `${name}.1.jsonl.gz`), second = path.join(tmp, `${name}.2.jsonl.gz`);
  node('run.mjs', [script, first]);
  node('run.mjs', [script, second], { quiet: true });
  const a = content(first), b = content(second);
  if (!a.equals(b)) {
    console.error(`build: ${name}: two runs differ (${a.length} vs ${b.length} bytes): the oracle is not deterministic here; nothing written`);
    failed++;
    continue;
  }
  fs.copyFileSync(first, path.join(EXPECTED_DIR, `${name}.jsonl.gz`));
  console.log(`  deterministic: two runs identical, sha256 ${sha256(a).slice(0, 16)} (${a.length} bytes of JSON lines)`);
}
fs.rmSync(tmp, { recursive: true, force: true });
if (failed > 0) process.exit(1);
console.log(`build: ${scripts.length} script(s) run twice each, all deterministic`);
