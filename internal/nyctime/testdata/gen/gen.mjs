// Generates internal/nyctime/testdata/golden.json.gz (gzipped JSON) from the TypeScript build.
//
//   node internal/nyctime/testdata/gen/gen.mjs        (cwd = repository root, after `npm run build`)
//
// The Go tests replay every input below and require the same result.
// No network, nothing outside testdata/ is written.
import fs from 'node:fs';
import path from 'node:path';
import zlib from 'node:zlib';
import { pathToFileURL } from 'node:url';

globalThis.fetch = () => { throw new Error('network is not allowed in golden generation'); };

const { nycTime, getServiceContext, nycIso, mtaLocalTimeToIso } =
  await import(pathToFileURL(path.resolve('dist/src/utils/time.js')).href);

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
const random = rng(20261226);
const between = (lo, hi) => Math.floor(lo + random() * (hi - lo));

// A result, or how the call failed
const outcome = fn => {
  try {
    return fn();
  } catch (e) {
    return { throws: e.name };
  }
};

const MIN = 60_000, HOUR = 3_600_000, DAY = 86_400_000;

// ---------------------------------------------------------------- nycIso
// Regular series: { start, step, values[] } — value i is nycIso(start + i * step)
const series = (start, end, step) => {
  const values = [];
  for (let ms = start; ms < end; ms += step) values.push(nycIso(ms));
  return { start, step, values };
};

// Every change of New York's UTC offset between two instants, to the millisecond
function offsetChanges(from, to) {
  const offsetAt = ms => nycIso(ms).replace(/^.*T\d\d:\d\d:\d\d/, '');
  const changes = [];
  let prev = from, prevOffset = offsetAt(from);
  for (let ms = from + 6 * HOUR; ms <= to; ms += 6 * HOUR) {
    const offset = offsetAt(ms);
    if (offset !== prevOffset) {
      let lo = prev, hi = ms; // offset(lo) = prevOffset, offset(hi) = offset
      while (hi - lo > 1) {
        const mid = Math.floor((lo + hi) / 2);
        if (offsetAt(mid) === prevOffset) lo = mid; else hi = mid;
      }
      changes.push(hi);
    }
    prev = ms;
    prevOffset = offset;
  }
  return changes;
}

const dstChanges = offsetChanges(Date.UTC(2026, 0, 1), Date.UTC(2028, 0, 1));
if (dstChanges.length !== 4) throw new Error(`expected 4 DST changes in 2026-2027, found ${dstChanges.length}`);

const isoSeries = [
  // 2026 and 2027, every hour and seven seconds
  series(Date.UTC(2026, 0, 1), Date.UTC(2028, 0, 1), HOUR + 7000),
  // Every local midnight candidate (04:00 and 05:00 UTC) of both years
  series(Date.UTC(2026, 0, 1, 4), Date.UTC(2028, 0, 1), DAY),
  series(Date.UTC(2026, 0, 1, 5), Date.UTC(2028, 0, 1), DAY),
  // Around each DST change: every minute for three hours either side, every second for five minutes either side
  ...dstChanges.flatMap(at => [
    series(at - 3 * HOUR, at + 3 * HOUR, MIN),
    series(at - 5 * MIN, at + 5 * MIN, 1000)
  ]),
  // A day of every-17-seconds values (seconds and minutes roll over)
  series(Date.UTC(2026, 11, 31, 12), Date.UTC(2027, 0, 1, 12), 17_000)
];

// Single points: [ms, result]
const isoInputs = new Set([
  0, -1, 1, 999, 1000, -1000, 1791765220000,
  Date.UTC(2026, 9, 12, 0, 33, 40), Date.UTC(2026, 11, 1, 17, 5, 0),
  8.64e15, -8.64e15, 8.64e15 + 1, -8.64e15 - 1, 8.64e15 + 2, 9e15, -9e15, 2 ** 53, -(2 ** 53), 2 ** 62, -(2 ** 62),
  Date.UTC(9999, 11, 31, 23, 59, 59), Date.UTC(10000, 0, 1, 12), Date.UTC(275760, 8, 13), Date.UTC(-271821, 3, 20),
  Date.UTC(1, 0, 1), Date.UTC(1900, 0, 1), Date.UTC(1970, 0, 1), Date.UTC(2038, 0, 19, 3, 14, 7), Date.UTC(2038, 0, 19, 3, 14, 8),
  Date.UTC(2100, 2, 14, 7), Date.UTC(2100, 10, 7, 6), Date.UTC(5000, 6, 1), Date.UTC(100000, 6, 1), Date.UTC(100000, 0, 1)
]);
// Years around the BC/AD boundary and other short years (the year is not padded)
for (const year of [-5000, -1000, -101, -100, -99, -10, -2, -1, 0, 1, 2, 9, 10, 99, 100, 101, 999, 1000, 1001, 1582, 1583, 1752]) {
  const d = new Date(Date.UTC(2000, 0, 1, 12));
  d.setUTCFullYear(year);
  isoInputs.add(d.getTime());
  isoInputs.add(d.getTime() + 182 * DAY);
  isoInputs.add(d.getTime() - 12 * HOUR);
}
// Every change of the offset since local mean time ended in 1883, up to 2100: the millisecond before, at, and after
for (const at of offsetChanges(Date.UTC(1880, 0, 1), Date.UTC(2101, 0, 1))) {
  for (const delta of [-1000, -1, 0, 1, 1000]) isoInputs.add(at + delta);
}
for (let i = 0; i < 3000; i++) isoInputs.add(between(-8.64e15, 8.64e15));
for (let i = 0; i < 3000; i++) isoInputs.add(between(Date.UTC(1880, 0, 1), Date.UTC(2101, 0, 1)));
for (let i = 0; i < 1000; i++) isoInputs.add(between(-6.3e13, Date.UTC(1884, 0, 1))); // years -30 to 1883, local mean time
for (let i = 0; i < 1000; i++) isoInputs.add(between(Date.UTC(2101, 0, 1), Date.UTC(12000, 0, 1)));

const isoPoints = [...isoInputs].sort((a, b) => a - b).map(ms => [ms, outcome(() => nycIso(ms))]);

// Numbers that are not integer timestamps: written as text so that NaN and Infinity survive JSON
const isoNumbers = [NaN, Infinity, -Infinity, 1.5, -1.5, 0.999, -0.999, -0, 1791765220000.75, -1791765220000.75,
  8.64e15 + 0.5, 1e16, -1e16, 1e21, 1.7976931348623157e308, 5e-324, 8639999999999999.5, -8639999999999999.5]
  .map(n => [Object.is(n, -0) ? '-0' : String(n), outcome(() => nycIso(n))]);

// ------------------------------------------------- nycTime, getServiceContext
// Every half hour of the weeks around the DST changes, plus ordinary weeks
const contextSeries = [
  [Date.UTC(2026, 1, 20), Date.UTC(2026, 2, 25)],
  [Date.UTC(2026, 5, 1), Date.UTC(2026, 5, 15)],
  [Date.UTC(2026, 9, 20), Date.UTC(2026, 10, 20)],
  [Date.UTC(2026, 11, 20), Date.UTC(2027, 0, 10)],
  [Date.UTC(2027, 2, 1), Date.UTC(2027, 2, 21)],
  [Date.UTC(2027, 9, 25), Date.UTC(2027, 10, 15)]
].map(([start, end]) => {
  const step = 30 * MIN;
  const values = [];
  for (let ms = start; ms < end; ms += step) {
    const now = new Date(ms);
    const time = nycTime(now);
    const ctx = getServiceContext(now);
    values.push([time.hour, time.weekday, ctx.isWeekend, ctx.timeOfDay, ctx.serviceNote]);
  }
  return { start, step, values };
});
const contextPoints = [0, -1, Date.UTC(1883, 10, 18, 16, 59, 59), Date.UTC(1883, 10, 18, 17), 8.64e15, -8.64e15,
  Date.UTC(2026, 8, 24, 0, 22), Date.UTC(2026, 8, 24, 5), Date.UTC(2026, 8, 26, 1),
  ...Array.from({ length: 500 }, () => between(Date.UTC(1880, 0, 1), Date.UTC(2101, 0, 1)))]
  .map(ms => {
    const now = new Date(ms);
    const time = nycTime(now);
    const ctx = getServiceContext(now);
    return [ms, time.hour, time.weekday, ctx.isWeekend, ctx.timeOfDay, ctx.serviceNote];
  });

// ------------------------------------------------------- mtaLocalTimeToIso
const pad = n => String(n).padStart(2, '0');
const mtaInputs = new Set();
const mta = (month, day, year, h12, minute, second, ampm) =>
  `${pad(month)}/${pad(day)}/${year} ${pad(h12)}:${pad(minute)}:${pad(second)} ${ampm}`;

// Five times on every day of 2026 and 2027, in the feed's format
for (let ms = Date.UTC(2026, 0, 1); ms < Date.UTC(2028, 0, 1); ms += DAY) {
  const d = new Date(ms);
  const [m, day, y] = [d.getUTCMonth() + 1, d.getUTCDate(), d.getUTCFullYear()];
  mtaInputs.add(mta(m, day, y, 12, 0, 0, 'AM'));
  mtaInputs.add(mta(m, day, y, 1, 30, 0, 'AM'));
  mtaInputs.add(mta(m, day, y, 2, 30, 0, 'AM'));
  mtaInputs.add(mta(m, day, y, 12, 30, 0, 'PM'));
  mtaInputs.add(mta(m, day, y, 11, 59, 59, 'PM'));
}
// Every minute from midnight to 4 AM on the DST days (the hour that does not exist, the hour that happens twice)
for (const [y, m, day] of [[2026, 3, 8], [2026, 11, 1], [2027, 3, 14], [2027, 11, 7], [2025, 3, 9], [2025, 11, 2]]) {
  for (let minute = 0; minute < 240; minute++) {
    const hour = Math.floor(minute / 60);
    mtaInputs.add(mta(m, day, y, hour === 0 ? 12 : hour, minute % 60, (minute * 7) % 60, 'AM'));
  }
}
// Random valid-looking and out-of-range fields
for (let i = 0; i < 1500; i++) {
  mtaInputs.add(mta(between(0, 14), between(0, 33), between(1990, 2040), between(0, 14), between(0, 60), between(0, 60), random() < 0.5 ? 'AM' : 'PM'));
}
for (let i = 0; i < 500; i++) {
  mtaInputs.add(`${between(0, 100)}/${between(0, 100)}/${String(between(0, 10000)).padStart(4, '0')} ${between(0, 100)}:${pad(between(0, 100))}:${pad(between(0, 100))} ${random() < 0.5 ? 'AM' : 'PM'}`);
}
// Shapes
for (const text of [
  '10/03/2026 07:20:00 PM', '12/24/2026 12:00:00 AM', '11/01/2026 12:30:00 PM', '', 'soon',
  '1/2/2026 3:04 PM', '1/2/2026 3:04PM', '1/2/2026 3:04pm', '1/2/2026 3:04 pm', '1/2/2026 3:04 Pm', '1/2/2026 3:04 pM',
  '1/2/2026 3:04:05PM', '1/2/2026 3:04:05 am', '01/02/2026 03:04:05 AM', '1/2/2026 3:04:5 PM', '1/2/2026 3:4 PM',
  '1/2/2026  3:04 PM', '1/2/2026 3:04  PM', '1/2/2026\t3:04 PM', '1/2/2026 3:04\tPM', '1/2/2026T3:04 PM',
  ' 1/2/2026 3:04 PM', '1/2/2026 3:04 PM ', '  1/2/2026 3:04 PM  ', '\t1/2/2026 3:04 PM\n', '1/2/2026 3:04 PM\r\n',
  '\u00a01/2/2026 3:04 PM\ufeff', '\u20281/2/2026 3:04 PM\u3000', '\u200b1/2/2026 3:04 PM', '1/2/2026 3:04 PM\u200b',
  '1/2/2026 3:04 PM\n1/2/2026 3:04 PM', '1/2/2026 3:04', '1/2/2026 3:04 XM', '1/2/2026 3:04 A', '1/2/2026 3:04 AMM', '1/2/2026 3:04 A.M.',
  '1/2/26 3:04 PM', '1/2/226 3:04 PM', '1/2/20266 3:04 PM', '001/2/2026 3:04 PM', '1/002/2026 3:04 PM', '1/2/2026 003:04 PM',
  '1-2-2026 3:04 PM', '2026-01-02 3:04 PM', '2026-10-03T19:20:00-04:00', '1/2/2026', '3:04 PM', 'PM', '/', '//', '1/2/2026 :04 PM',
  '１/2/2026 3:04 PM', '1/2/2026 3:04 ＰＭ', '1/2/2026 3:04 \u212aM', '1/2/2026 3:04 P\u039c', '١/٢/٢٠٢٦ ٣:٠٤ PM',
  '+1/2/2026 3:04 PM', '-1/2/2026 3:04 PM', '1/2/2026 -3:04 PM', '1.0/2/2026 3:04 PM', '1/2/2026 3:04:05.123 PM',
  '0/0/0000 0:00 AM', '0/0/2026 0:00 am', '00/00/2026 00:00:00 AM', '13/45/2026 99:99:99 PM', '99/99/9999 99:99:99 PM', '12/31/9999 11:59:59 PM',
  '1/1/2026 12:00 AM', '1/1/2026 12:00 PM', '1/1/2026 0:00 AM', '1/1/2026 0:00 PM', '1/1/2026 13:00 AM', '1/1/2026 13:00 PM',
  '1/1/2026 24:00 AM', '1/1/2026 24:00 PM', '1/1/2026 23:59:60 PM', '2/29/2026 12:00 PM', '2/29/2028 12:00 PM', '2/30/2028 12:00 PM',
  '01/01/0000 12:00:00 AM', '01/01/0001 12:00:00 AM', '01/01/0050 12:00:00 AM', '01/01/0099 12:00:00 AM', '12/31/0099 11:59:59 PM',
  '01/01/0100 12:00:00 AM', '01/01/0999 12:00:00 AM', '01/01/1000 12:00:00 AM', '01/01/1800 12:00:00 AM', '06/15/1883 12:00:00 PM',
  '11/18/1883 11:59:59 AM', '11/18/1883 12:00:00 PM', '11/18/1883 12:03:57 PM', '11/18/1883 12:03:58 PM', '11/18/1883 12:10:00 PM',
  '11/18/1883 04:59:59 PM', '11/18/1883 05:00:00 PM', '11/18/1883 05:00:01 PM', '11/18/1883 09:59:59 PM', '11/18/1883 10:00:00 PM',
  '11/19/1883 12:00:00 AM', '01/01/1884 12:00:00 AM', '01/01/1900 12:00:00 AM', '03/31/1918 02:30:00 AM', '02/09/1942 03:00:00 AM',
  '08/14/1945 07:00:00 PM', '09/30/1945 01:30:00 AM', '01/06/1974 02:30:00 AM', '04/26/1987 02:30:00 AM', '10/25/1987 01:30:00 AM',
  '04/02/2006 02:30:00 AM', '03/11/2007 02:30:00 AM', '11/04/2007 01:30:00 AM', '03/08/2099 02:30:00 AM', '11/01/2099 01:30:00 AM'
]) mtaInputs.add(text);

const mtaCases = [...mtaInputs].map(text => [text, outcome(() => mtaLocalTimeToIso(text))]);
const mtaNullish = [mtaLocalTimeToIso(null), mtaLocalTimeToIso(undefined)];

const golden = {
  generatedWith: { node: process.version, icu: process.versions.icu, tz: process.versions.tz },
  dstChanges,
  isoSeries,
  isoPoints,
  isoNumbers,
  contextSeries,
  contextPoints,
  mtaCases,
  mtaNullish
};
const out = path.resolve('internal/nyctime/testdata/golden.json.gz');
fs.writeFileSync(out, zlib.gzipSync(JSON.stringify(golden) + '\n', { level: 9 }));

const count = isoSeries.reduce((n, s) => n + s.values.length, 0) + isoPoints.length + isoNumbers.length +
  contextSeries.reduce((n, s) => n + s.values.length, 0) + contextPoints.length + mtaCases.length;
console.log(`wrote ${out}: ${count} cases (${(fs.statSync(out).size / 1024).toFixed(0)} KB)`);
