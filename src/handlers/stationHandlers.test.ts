import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import fs from 'fs';
import path from 'path';
import { parseCSV } from '../utils/csvParser.js';

// Real rows from the MTA Subway Stations dataset and GTFS stops.txt (captured 2026-09-24;
// 726, B10, R14, H04, H12 added 2026-10-11)
const fixtureDir = path.join(__dirname, '../__fixtures__');
const stationRows = JSON.parse(fs.readFileSync(path.join(fixtureDir, 'stations.json'), 'utf-8'));
const stops = parseCSV(fs.readFileSync(path.join(fixtureDir, 'stops.txt'), 'utf-8'));

const NOW = Date.UTC(2026, 8, 24, 1, 0, 0);
const inMinutes = (m: number) => String(Math.floor((NOW + m * 60_000) / 1000));
const tripTo = (routeId: string, tripId: string, stopId: string, minutes: number, terminal: string) => ({
  tripUpdate: {
    trip: { routeId, tripId },
    stopTimeUpdate: [
      { stopId, arrival: { time: inMinutes(minutes) } },
      { stopId: terminal, arrival: { time: inMinutes(minutes + 20) } }
    ]
  }
});
// Terminal is a stop outside every fixture complex, so each trip yields one arrival
const trip = (routeId: string, tripId: string, stopId: string, minutes: number) => tripTo(routeId, tripId, stopId, minutes, '999N');

vi.mock('../services/mtaService.js', () => ({
  fetchMTAData: vi.fn(async () => ({
    entity: [
      { ...trip('6', 't1', '635N', 2), tripUpdate: { ...trip('6', 't1', '635N', 2).tripUpdate, trip: { routeId: '6', tripId: 't1', '.nyctTripDescriptor': { isAssigned: true } } } },
      trip('6X', 't2', '635N', 4),
      trip('4', 't3', '635S', 3),
      trip('L', 't4', 'L03N', 5),
      trip('1', 't5', '130S', 1),
      trip('F', 't6', 'D18N', 2),
      trip('7', 't7', '725N', 6),
      trip('A', 't8', 'A27N', 7),
      tripTo('4', 't9', '635N', 8, '401N'),   // uptown to Woodlawn (Bronx)
      tripTo('Q', 't10', 'R20S', 9, 'D43S'),  // downtown to Coney Island (Brooklyn), terminates there
      trip('D', 't11', 'D43N', 3),            // departs Coney Island
      tripTo('7', 't13', '726N', 4, '701N'),  // departs Hudson Yards, the dataset's "Last Stop" platform
      // Rockaway Park shuttle as the feed sends it: ends at relay track H19N, past Broad Channel
      { tripUpdate: { trip: { routeId: 'H', tripId: 't14' }, stopTimeUpdate: [
        { stopId: 'H12N', arrival: { time: inMinutes(3) } },
        { stopId: 'H04N', arrival: { time: inMinutes(9) } },
        { stopId: 'H19N', arrival: { time: inMinutes(12) } }
      ] } },
      { tripUpdate: { trip: { routeId: 'GS', tripId: 't12' }, stopTimeUpdate: [{ stopId: '902N', arrival: { time: inMinutes(2) } }] } } // shuttle ending at Times Sq
    ],
    feedStatus: { successful: 8, failed: 0, failedFeeds: [] }
  })),
  fetchMTAAlerts: vi.fn(),
  fetchEquipmentOutages: vi.fn(),
  fetchEquipmentList: vi.fn()
}));

vi.mock('../services/stationService.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../services/stationService.js')>();
  return {
    ...actual,
    ensureDataLoaded: vi.fn(async () => {}),
    getStopsData: () => stops,
    getStopName: (id: string) => stops.find(s => s.stop_id === id.replace(/[NS]$/, ''))?.stop_name ?? id,
    getTransfersData: () => [],
    // Static GTFS has every stop except the relay track H19 the Rockaway Park shuttle ends at
    isKnownStop: (id: string) => !id.startsWith('H19')
  };
});

vi.mock('../services/stationInfoService.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../services/stationInfoService.js')>();
  return { ...actual, ensureStationInfoLoaded: vi.fn(async () => {}) };
});

const { setStations } = await import('../services/stationInfoService.js');
const { fetchMTAData } = await import('../services/mtaService.js');
const { handleNextTrains, handleFindStation, handleNearestStation, handleStationTransfers } = await import('./toolHandlers.js');

const payload = (result: { content: { text: string }[] }) => JSON.parse(result.content[0].text);

afterEach(() => { setStations(stationRows); });

describe('audit regressions', () => {
  it('resolves the transfer follow-up using the stop_id offered in the ambiguity response', async () => {
    const choice = payload(await handleStationTransfers({ station: '23 st' })).data.options[0];
    const result = payload(await handleStationTransfers({ stop_id: choice.stopIds[0] } as any));
    expect(result.status).toBe('success');
    expect(result.data.ambiguous).toBeUndefined();
    expect(result.data.connections.map((c: any) => c.stopId)).toContain(choice.stopIds[0]);
  });

  it('requires accessibility on the requested line, not another line in the complex', async () => {
    const result = payload(await handleNearestStation({ lat: 40.7359, lon: -73.9906, radius: 600, accessible_only: true, service_filter: ['6'] }));
    expect(result.data.map((s: any) => s.name)).not.toContain('14 St-Union Sq');
    expect(result.data.map((s: any) => s.name)).toContain('23 St-Baruch College');
  });

  it('keeps same-name stations separate when the station metadata feed is unavailable', async () => {
    setStations([]);
    const result = payload(await handleNextTrains({ station: '23 st' }));
    expect(result.data.ambiguous).toBe(true);
    expect(result.data.options.filter((s: any) => s.name === '23 St')).toHaveLength(4);
  });

  it('does not return southbound trains for an explicit N request with no northbound service', async () => {
    const result = payload(await handleNextTrains({ stop_id: '130', direction: 'N' }));
    expect(result.data.arrivals).toEqual([]);
    expect(result.data.note).toMatch(/No upcoming trains match/);
  });

  it('excludes canceled trips and skipped stops even when the feed supplies arrival times', async () => {
    const canceled = trip('6', 'canceled', '635N', 1) as any;
    canceled.tripUpdate.trip.scheduleRelationship = 'CANCELED';
    const skipped = trip('6', 'skipped', '635N', 2) as any;
    skipped.tripUpdate.stopTimeUpdate[0].scheduleRelationship = 'SKIPPED';
    vi.mocked(fetchMTAData).mockResolvedValueOnce({ entity: [canceled, skipped, trip('6', 'running', '635N', 3)] } as any);
    const result = payload(await handleNextTrains({ stop_id: '635N' }));
    expect(result.data.arrivals.map((a: any) => a.tripId)).toEqual(['running']);
  });

  it('reports missing predictions without guessing a suspension', async () => {
    vi.mocked(fetchMTAData).mockResolvedValueOnce({ entity: [] } as any);
    const result = payload(await handleNextTrains({ stop_id: '635N' }));
    expect(result.data.count).toBe(0);
    expect(result.data.note).toContain('currently reported by the MTA');
    expect(result.data.note).not.toMatch(/suspended|may not run/);
  });

  it('continues excluding expired arrivals when predictions come from an earlier snapshot', async () => {
    vi.mocked(fetchMTAData).mockResolvedValueOnce({ entity: [trip('6', 'past', '635N', -2), trip('6', 'future', '635N', 2)] } as any);
    const result = payload(await handleNextTrains({ stop_id: '635N' }));
    expect(result.data.arrivals.map((a: any) => a.tripId)).toEqual(['future']);
  });

  it('identifies arrivals served from a stale feed', async () => {
    vi.mocked(fetchMTAData).mockResolvedValueOnce({ entity: [trip('6', 'cached', '635N', 3)], feedStatus: { failedFeeds: [], staleFeeds: ['1234567s'] } } as any);
    const result = payload(await handleNextTrains({ stop_id: '635N' }));
    expect(result.data.staleFeeds).toEqual(['1234567s']);
    expect(result.data.note).toMatch(/cached/i);
  });

  it('rejects impossible coordinates instead of computing a plausible nearby station', async () => {
    const result = await handleNearestStation({ lat: 400, lon: -74 });
    expect(result.isError).toBe(true);
  });
});

beforeAll(() => {
  setStations(stationRows);
  vi.useFakeTimers();
  vi.setSystemTime(NOW);
});

describe('next_trains', () => {
  it('filters by direction using the MTA platform label', async () => {
    const { data } = payload(await handleNextTrains({ station: 'union sq', direction: 'uptown' }));
    expect(data.arrivals.map((a: any) => a.line)).toEqual(['6', '6', '4']);
    expect(data.arrivals.every((a: any) => a.direction === 'Uptown')).toBe(true);
  });

  it('labels each arrival with its direction and platform stop ID', async () => {
    const { data } = payload(await handleNextTrains({ station: 'union sq' }));
    expect(data.arrivals.find((a: any) => a.line === 'L')).toMatchObject({ direction: 'West Side', stopId: 'L03N' });
    // Directions of trains actually coming (no Brooklyn-bound L in this snapshot)
    expect(data.availableDirections.sort()).toEqual(['Downtown', 'Uptown', 'West Side']);
  });

  it('marks arrivals from dispatched trains as confirmed', async () => {
    const { data } = payload(await handleNextTrains({ station: 'union sq', line: '6' }));
    expect(data.arrivals.map((a: any) => [a.tripId, a.confirmed])).toEqual([['t1', true], ['t2', false]]);
  });

  it('line "6" includes the 6X express, shown as the 6 with express: true', async () => {
    const { data } = payload(await handleNextTrains({ station: 'union sq', line: '6' }));
    expect(data.arrivals).toMatchObject([{ line: '6' }, { line: '6', express: true, routeId: '6X' }]);
    expect(data.arrivals[0].express).toBeUndefined();
    expect(data.arrivals[0].routeId).toBeUndefined();
  });

  it('gives arrival times as New York local time and minutes away', async () => {
    const { data } = payload(await handleNextTrains({ stop_id: '130' }));
    // NOW is 2026-09-24 01:00 UTC = 9:00 PM ET; the 1 train is due in 1 minute
    expect(data.arrivals[0]).toMatchObject({ arrivalTime: '2026-09-23T21:01:00-04:00', minutesAway: 1 });
    expect(data.arrivals[0].arrivalTimestamp).toBe(NOW + 60_000);
  });

  it('asks which station when a name matches several separate stations', async () => {
    const { data } = payload(await handleNextTrains({ station: '23 st' }));
    expect(data.ambiguous).toBe(true);
    expect(data.arrivals).toEqual([]);
    expect(data.options.map((o: any) => o.lines.join(''))).toEqual(expect.arrayContaining(['RW', 'CE', 'FM', '1']));
  });

  it('a line resolves the ambiguity', async () => {
    const { data } = payload(await handleNextTrains({ station: '23 st', line: 'F' }));
    expect(data.ambiguous).toBeUndefined();
    expect(data.arrivals).toMatchObject([{ line: 'F', stopId: 'D18N' }]);
  });

  it('a stop_id resolves the ambiguity', async () => {
    const { data } = payload(await handleNextTrains({ stop_id: '130' }));
    expect(data.arrivals).toMatchObject([{ line: '1', direction: 'Downtown' }]);
  });

  it('treats a whole complex as one station (Times Sq includes the 7 and Port Authority A/C/E)', async () => {
    const { data } = payload(await handleNextTrains({ station: 'times sq-42 st' }));
    expect(data.ambiguous).toBeUndefined();
    expect(data.arrivals.map((a: any) => a.line).sort()).toEqual(['7', 'A']);
  });

  it('shows all directions with a note when the direction does not apply', async () => {
    const { data } = payload(await handleNextTrains({ stop_id: '130', direction: 'queens' }));
    expect(data.arrivals).toHaveLength(1);
    expect(data.note).toMatch(/No upcoming trains match "queens"/);
  });

  it('matches direction against the destination and its borough', async () => {
    const bronx = payload(await handleNextTrains({ station: 'union sq', direction: 'bronx' })).data;
    expect(bronx.arrivals).toMatchObject([{ line: '4', destination: 'Woodlawn', destinationBorough: 'Bronx' }]);

    const coney = payload(await handleNextTrains({ station: 'union sq', direction: 'coney island' })).data;
    expect(coney.arrivals.map((a: any) => a.line)).toEqual(['Q']);

    const brooklyn = payload(await handleNextTrains({ station: 'union sq', direction: 'brooklyn' })).data;
    expect(brooklyn.arrivals.map((a: any) => a.line)).toEqual(['Q']);
  });

  it('leaves out trains that end their run at the station', async () => {
    const coney = payload(await handleNextTrains({ stop_id: 'D43' })).data;
    expect(coney.arrivals.map((a: any) => a.tripId)).toEqual(['t11']);

    const timesSq = payload(await handleNextTrains({ station: 'times sq-42 st', line: 'S' })).data;
    expect(timesSq.arrivals).toEqual([]);
  });

  it('explains an empty result, including a line that does not stop there', async () => {
    const b = payload(await handleNextTrains({ station: 'union sq', line: 'B' })).data;
    expect(b.note).toMatch(/The B isn't a daytime line at 14 St-Union Sq .*night and weekend service can differ/);

    const n = payload(await handleNextTrains({ station: 'times sq-42 st', line: 'N' })).data;
    expect(n.note).toMatch(/No upcoming N trains/);
    expect(n.note).not.toMatch(/isn't a daytime line/);
  });

  it('clamps limit to 1-10', async () => {
    expect(payload(await handleNextTrains({ station: 'union sq', limit: -3 })).data.count).toBe(1);
    expect(payload(await handleNextTrains({ station: 'union sq', limit: 500 })).data.count).toBeLessThanOrEqual(10);
  });

  it('offers every major hub on a numbered street ("42nd st" includes Grand Central)', async () => {
    const { data } = payload(await handleNextTrains({ station: '42nd st' }));
    expect(data.ambiguous).toBe(true);
    const lines = data.options.map((o: any) => o.lines.join(''));
    // Grand Central, Bryant Pk, Times Sq complex
    expect(lines.sort()).toEqual(['1237ACENQRSW', '4567S', '7BDFM']);
  });

  it('understands ordinals and offers the major hubs ("34th street")', async () => {
    const { data } = payload(await handleNextTrains({ station: '34th street' }));
    expect(data.ambiguous).toBe(true);
    expect(data.options.map((o: any) => o.name).sort()).toEqual(['34 St-Herald Sq', '34 St-Hudson Yards', '34 St-Penn Station', '34 St-Penn Station']);
  });

  it('offers stations named the query plus a qualifier ("57 st" includes 57 St-7 Av)', async () => {
    const plain = payload(await handleNextTrains({ station: '57 st' })).data;
    expect(plain.options.map((o: any) => o.name).sort()).toEqual(['57 St', '57 St-7 Av']);

    const baruch = payload(await handleNextTrains({ station: '23 st' })).data;
    expect(baruch.options.map((o: any) => o.name)).toContain('23 St-Baruch College');
  });

  it('a line picks the station it serves, even when another name fits better', async () => {
    const n = payload(await handleNextTrains({ station: '57 st', line: 'N' })).data;
    expect(n).toMatchObject({ station: '57 St-7 Av', stopIds: ['R14'] });
    expect(n.note ?? '').not.toMatch(/isn't a daytime line/);

    const six = payload(await handleNextTrains({ station: '23rd street', line: '6' })).data;
    expect(six).toMatchObject({ station: '23 St-Baruch College', stopIds: ['634'] });
  });

  it('"N" and "s" pick the platform direction, not destinations containing the letter', async () => {
    const north = payload(await handleNextTrains({ station: 'union sq', direction: 'N' })).data;
    expect(north.arrivals.map((a: any) => a.tripId).sort()).toEqual(['t1', 't2', 't4', 't9']);

    const south = payload(await handleNextTrains({ station: 'union sq', direction: 's' })).data;
    expect(south.arrivals.map((a: any) => a.tripId).sort()).toEqual(['t10', 't3']);
  });

  it('understands "-bound" and "to the ..." directions', async () => {
    const bronx = payload(await handleNextTrains({ station: 'union sq', direction: 'to the Bronx' })).data;
    expect(bronx.arrivals.map((a: any) => a.tripId)).toEqual(['t9']);

    const coney = payload(await handleNextTrains({ station: 'union sq', direction: 'Coney Island-bound' })).data;
    expect(coney.arrivals.map((a: any) => a.tripId)).toEqual(['t10']);
  });

  it('a platform stop_id ("635N") returns only that platform', async () => {
    const { data } = payload(await handleNextTrains({ stop_id: '635n' }));
    expect(data.arrivals.map((a: any) => a.stopId)).toEqual(['635N', '635N', '635N']);
    expect(data.arrivals.map((a: any) => a.line)).toEqual(['6', '6', '4']);
  });

  it('names the last real station as the destination when the feed ends a trip on a relay track', async () => {
    const beach90 = payload(await handleNextTrains({ station: 'beach 90 st' })).data;
    expect(beach90.arrivals).toMatchObject([{ line: 'S', routeId: 'H', destination: 'Broad Channel' }]);

    // ...and the shuttle ends its run at Broad Channel, so it isn't a train to board there
    const broadChannel = payload(await handleNextTrains({ station: 'broad channel' })).data;
    expect(broadChannel.arrivals).toEqual([]);
  });

  it('labels trains leaving a terminal with their direction, not "Last Stop"', async () => {
    const { data } = payload(await handleNextTrains({ station: 'hudson yards' }));
    expect(data.arrivals).toMatchObject([{ line: '7', stopId: '726N', direction: 'Queens' }]);
    expect(data.availableDirections).toEqual(['Queens']);
  });
});

// A dispatched train and the station stops left on its trip, as [platform, minutes from now]
const run = (routeId: string, tripId: string, stops: [string, number][], isAssigned = true) => ({
  tripUpdate: {
    trip: { routeId, tripId, '.nyctTripDescriptor': { isAssigned } },
    stopTimeUpdate: stops.map(([stopId, minutes]) => ({ stopId, arrival: { time: inMinutes(minutes) } }))
  }
});
const feed = (...entity: any[]) => ({ entity, feedStatus: { successful: 8, failed: 0, failedFeeds: [] } }) as any;

describe('next_trains with a destination (to)', () => {
  // Uptown from Union Sq: the 6 local stops at 23 St-Baruch, the 4 express runs straight to Grand Central
  const uptown = () => feed(
    run('6', 'local', [['635N', 2], ['634N', 4], ['631N', 9], ['999N', 30]]),
    run('4', 'express', [['635N', 4], ['631N', 7], ['401N', 40]]),
    run('4', 'downtown', [['631S', -3], ['635S', 1], ['999S', 20]]),
    run('L', 'crosstown', [['L03N', 3], ['999N', 20]]),
    run('R', 'broadway', [['R20N', 3], ['R19N', 5], ['R17N', 8], ['999N', 30]])
  );

  it('keeps only trains that also stop at the destination, with the arrival there', async () => {
    vi.mocked(fetchMTAData).mockResolvedValueOnce(uptown());
    const { data, message } = payload(await handleNextTrains({ station: 'union sq', to: 'grand central' }));
    expect(data.arrivals.map((a: any) => a.tripId)).toEqual(['local', 'express']);
    expect(data.arrivals[0].to).toEqual({
      station: 'Grand Central-42 St', stopId: '631N', stops: 2,
      arrivalTime: '2026-09-23T21:09:00-04:00', minutesAway: 9, rideMinutes: 7
    });
    expect(data.arrivals[1].to).toMatchObject({ stops: 1, minutesAway: 7, rideMinutes: 3 });
    expect(data.to.stations.map((s: any) => s.name)).toEqual(['Grand Central-42 St']);
    expect(message).toBe('Found 2 upcoming trains from 14 St-Union Sq that also stop at "grand central"');
  });

  it('says when a later train gets there first (local vs express)', async () => {
    vi.mocked(fetchMTAData).mockResolvedValueOnce(uptown());
    const { data } = payload(await handleNextTrains({ station: 'union sq', to: 'grand central' }));
    expect(data.note).toMatch(/not the first to arrive: the 4 leaving in 4 min reaches Grand Central-42 St in 7 min, the first train listed in 9 min/);

    vi.mocked(fetchMTAData).mockResolvedValueOnce(uptown());
    const local = payload(await handleNextTrains({ station: 'union sq', to: 'grand central', line: '6' })).data;
    expect(local.note).toBeUndefined();
  });

  it('ignores trains coming from the destination and trains that skip it', async () => {
    const skipping = run('6', 'skips', [['635N', 1], ['631N', 6], ['999N', 30]]) as any;
    skipping.tripUpdate.stopTimeUpdate[1].scheduleRelationship = 'SKIPPED';
    vi.mocked(fetchMTAData).mockResolvedValueOnce(feed(skipping, run('4', 'downtown', [['631S', -3], ['635S', 1], ['999S', 20]])));
    const { data } = payload(await handleNextTrains({ station: 'union sq', to: 'grand central' }));
    expect(data.arrivals).toEqual([]);
    expect(data.note).toMatch(/None of the upcoming trains the MTA reports at 14 St-Union Sq also stops at "grand central"/);
    expect(data.to.stations.map((s: any) => s.name)).toEqual(['Grand Central-42 St']);
  });

  it('counts the last stop of a train as reachable', async () => {
    const { data } = payload(await handleNextTrains({ station: 'union sq', to: 'woodlawn' }));
    expect(data.arrivals).toMatchObject([{ line: '4', tripId: 't9', to: { station: 'Woodlawn', stopId: '401N', stops: 1 } }]);
  });

  it('a name that fits several stations uses the ones the trains stop at, and says so', async () => {
    vi.mocked(fetchMTAData).mockResolvedValueOnce(uptown());
    const { data } = payload(await handleNextTrains({ station: 'union sq', to: '23 st' }));
    expect(data.ambiguous).toBeUndefined();
    expect(data.arrivals.map((a: any) => [a.line, a.to.station, a.to.stopId])).toEqual([
      ['6', '23 St-Baruch College', '634N'],
      ['R', '23 St', 'R19N']
    ]);
    expect(data.to.stations.map((s: any) => s.stopIds)).toEqual([['634'], ['R19']]);
    expect(data.note).toMatch(/"23 st" fits 2 different stations/);
  });

  it('to_stop_id picks one station (a platform ID works too)', async () => {
    vi.mocked(fetchMTAData).mockResolvedValueOnce(uptown());
    const { data, message } = payload(await handleNextTrains({ station: 'union sq', to_stop_id: 'r19n' }));
    expect(data.arrivals.map((a: any) => a.tripId)).toEqual(['broadway']);
    expect(data.note).toBeUndefined();
    expect(message).toBe('Found 1 upcoming trains from 14 St-Union Sq that also stop at 23 St');
  });

  it('still names the stop when the feed has no time for it', async () => {
    const untimed = run('6', 'untimed', [['635N', 2], ['631N', 9], ['999N', 30]]) as any;
    delete untimed.tripUpdate.stopTimeUpdate[1].arrival;
    vi.mocked(fetchMTAData).mockResolvedValueOnce(feed(untimed));
    const { data } = payload(await handleNextTrains({ station: 'union sq', to: 'grand central' }));
    expect(data.arrivals[0].to).toEqual({ station: 'Grand Central-42 St', stopId: '631N', stops: 1 });
  });

  it('rejects a destination that is unknown or the boarding station itself', async () => {
    const unknown = await handleNextTrains({ station: 'union sq', to: 'zzzz' });
    expect(unknown.isError).toBe(true);
    expect(payload(unknown).message).toBe('Destination not found. No stations found matching "zzzz"');

    const same = await handleNextTrains({ station: 'times sq-42 st', to: 'port authority' });
    expect(same.isError).toBe(true);
    expect(payload(same).message).toMatch(/is Times Sq-42 St, the station the rider is leaving from/);
  });
});

describe('next_trains train position', () => {
  const secondsAgo = (s: number) => String(Math.floor((NOW - s * 1000) / 1000));
  const vehicle = (tripId: string, stopId: string, fields: Record<string, unknown> = {}) => ({
    vehicle: { trip: { tripId }, stopId, currentStopSequence: 12, timestamp: secondsAgo(20), ...fields }
  });
  // Uptown 6: Union Sq, 23 St-Baruch College, Grand Central (where the rider waits), then on
  const six = (isAssigned = true) => run('6', 'six', [['635N', 0], ['634N', 2], ['631N', 6], ['999N', 30]], isAssigned);
  const atGrandCentral = async (...entity: any[]) => {
    vi.mocked(fetchMTAData).mockResolvedValueOnce(feed(...entity));
    return payload(await handleNextTrains({ stop_id: '631N' })).data.arrivals[0];
  };

  it('says where the train is stopped and how many stops away it is', async () => {
    const arrival = await atGrandCentral(six(), vehicle('six', '635N', { currentStatus: 'STOPPED_AT' }));
    expect(arrival.position).toEqual({ status: 'stopped_at', station: '14 St-Union Sq', asOf: '2026-09-23T20:59:40-04:00', secondsAgo: 20 });
    expect(arrival.stopsAway).toBe(2);
  });

  it('counts the stop a moving train is heading to', async () => {
    const approaching = await atGrandCentral(six(), vehicle('six', '634N', { currentStatus: 'INCOMING_AT' }));
    expect(approaching).toMatchObject({ position: { status: 'approaching', station: '23 St-Baruch College' }, stopsAway: 2 });

    // No status means "in transit to" when the feed gives a stop sequence (numbered lines)
    const nextStop = await atGrandCentral(six(), vehicle('six', '631N'));
    expect(nextStop).toMatchObject({ position: { status: 'in_transit_to', station: 'Grand Central-42 St' }, stopsAway: 1 });

    const here = await atGrandCentral(six(), vehicle('six', '631N', { currentStatus: 'STOPPED_AT' }));
    expect(here).toMatchObject({ position: { status: 'stopped_at' }, stopsAway: 0 });
  });

  it('reports a lettered-line train as departed once its last station is off the trip', async () => {
    // The R left Union Sq (R20N) two minutes ago; its trip now starts at 23 St
    vi.mocked(fetchMTAData).mockResolvedValueOnce(feed(
      run('R', 'r', [['R19N', 1], ['R17N', 4], ['999N', 30]]),
      vehicle('r', 'R20N', { currentStatus: 'STOPPED_AT', timestamp: secondsAgo(120) })
    ));
    const { data } = payload(await handleNextTrains({ stop_id: 'R17' }));
    expect(data.arrivals[0]).toMatchObject({
      position: { status: 'departed', station: '14 St-Union Sq', secondsAgo: 120 },
      stopsAway: 2
    });
  });

  it('gives no position to a trip that has not started', async () => {
    // Lettered-line placeholder: no status, no stop sequence, timestamped with the scheduled departure
    const placeholder = { vehicle: { trip: { tripId: 'six' }, stopId: '635N', timestamp: secondsAgo(-600) } };
    expect((await atGrandCentral(six(false), placeholder)).position).toBeUndefined();
    expect((await atGrandCentral(six(), placeholder)).position).toBeUndefined();
    // ...not even after the scheduled time has passed, nor for a trip the MTA has not assigned a train to
    expect((await atGrandCentral(six(), { vehicle: { ...placeholder.vehicle, timestamp: secondsAgo(90) } })).position).toBeUndefined();
    const unassigned = await atGrandCentral(six(false), vehicle('six', '635N', { currentStatus: 'STOPPED_AT' }));
    expect(unassigned.confirmed).toBe(false);
    expect(unassigned.position).toBeUndefined();
    expect(unassigned.stopsAway).toBeUndefined();
  });

  it('gives no position when the report contradicts the prediction or names no station', async () => {
    // Reported beyond the rider's station while still predicted to arrive there
    expect((await atGrandCentral(six(), vehicle('six', '999N', { currentStatus: 'STOPPED_AT' }))).position).toBeUndefined();
    // A relay track, not a station
    expect((await atGrandCentral(six(), vehicle('six', 'H19N', { currentStatus: 'STOPPED_AT' }))).position).toBeUndefined();
    // No report for this train at all
    expect((await atGrandCentral(six(), vehicle('other', '635N', { currentStatus: 'STOPPED_AT' }))).position).toBeUndefined();
  });

  it('keeps the position but not the count when a moving train heads to a stop the trip does not list', async () => {
    const arrival = await atGrandCentral(six(), vehicle('six', 'R20N', { currentStatus: 'IN_TRANSIT_TO' }));
    expect(arrival.position).toMatchObject({ status: 'in_transit_to', station: '14 St-Union Sq' });
    expect(arrival.stopsAway).toBeUndefined();
  });
});

describe('find_station', () => {
  it('returns one entry per complex with lines and accessibility', async () => {
    const { data } = payload(await handleFindStation({ query: '23 st' }));
    const plain = data.stations.filter((s: any) => s.name === '23 St');
    expect(plain).toHaveLength(4);
    expect(plain.every((s: any) => s.accessibility === 'none')).toBe(true);
  });

  it('reports partial accessibility for a complex with some accessible platforms', async () => {
    const { data } = payload(await handleFindStation({ query: 'union sq' }));
    expect(data.stations[0]).toMatchObject({ name: '14 St-Union Sq', lines: ['4', '5', '6', 'L', 'N', 'Q', 'R', 'W'], accessibility: 'partial' });
    expect(data.stations[0].accessibilityNotes).toBe('Accessible: N Q R W, L. Not accessible: 4 5 6');
  });
});

describe('nearest_station', () => {
  const unionSq = { lat: 40.7359, lon: -73.9906 };

  it('lists each complex once with its lines', async () => {
    const { data } = payload(await handleNearestStation({ ...unionSq, radius: 600 }));
    expect(data.filter((s: any) => s.name === '14 St-Union Sq')).toHaveLength(1);
    expect(data[0].lines).toContain('L');
  });

  it('service_filter keeps only stations serving the line', async () => {
    const { data } = payload(await handleNearestStation({ ...unionSq, radius: 2000, service_filter: ['F'] }));
    expect(data.map((s: any) => s.name)).toEqual(['23 St', '34 St-Herald Sq']);
  });

  it('says how far the closest station is when none is in range', async () => {
    const hudson = payload(await handleNearestStation({ lat: 40.73, lon: -74.03, radius: 500 }));
    expect(hudson.data).toEqual([]);
    expect(hudson.message).toMatch(/The closest is .+ \(stopId \w+\), \d+m away/);

    const offMap = payload(await handleNearestStation({ lat: 0, lon: 0 }));
    expect(offMap.message).toMatch(/km away — check the coordinates/);

    // The closest station that matches the filters (the 7 at 5 Av, in the Bryant Pk complex)
    const seven = payload(await handleNearestStation({ ...unionSq, radius: 300, service_filter: ['7'] }));
    expect(seven.message).toMatch(/The closest is 42 St-Bryant Pk \(stopId D16\)/);
  });

  it('treats a zero or negative radius as the 1000m default', async () => {
    const { message } = payload(await handleNearestStation({ ...unionSq, radius: -5 }));
    expect(message).toMatch(/within 1000m/);
  });

  it('accessible_only drops inaccessible stations', async () => {
    const { data } = payload(await handleNearestStation({ ...unionSq, radius: 2000, accessible_only: true }));
    expect(data.length).toBeGreaterThan(0);
    expect(data.every((s: any) => s.accessibility !== 'none')).toBe(true);
    expect(data.map((s: any) => s.name)).not.toContain('23 St');
  });
});

describe('station_transfers', () => {
  it('asks which station for an ambiguous name', async () => {
    const { data } = payload(await handleStationTransfers({ station: '23 st' }));
    expect(data.ambiguous).toBe(true);
    expect(data.options).toHaveLength(5);
    expect(data.options.map((o: any) => o.name)).toContain('23 St-Baruch College');
  });

  it('lists every line reachable in the complex', async () => {
    const { data } = payload(await handleStationTransfers({ station: 'times sq' }));
    expect(data.lines).toEqual(['1', '2', '3', '7', 'A', 'C', 'E', 'N', 'Q', 'R', 'S', 'W']);
    expect(data.connections.map((c: any) => c.stopId).sort()).toEqual(['127', '725', '902', 'A27', 'R16']);
  });
});
