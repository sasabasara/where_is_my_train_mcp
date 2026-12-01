import { fetchMTAData, fetchEquipmentOutages, fetchEquipmentList } from "../services/mtaService.js";
import { getSubwayAlerts } from "../services/alertService.js";
import {
  ensureStationInfoLoaded,
  getStationInfo,
  getComplexStations,
  getComplexRoutes,
  routeMatchesLine,
  stationServesLine,
  directionLabel,
  directionMatches,
  normalizeDirection,
  compassDirection,
  riderLine,
  riderLines,
  sortRoutes
} from "../services/stationInfoService.js";
import { StationMatcher, getStopsData, getTransfersData, getRoutesData, getStopName, isKnownStop, ensureDataLoaded } from "../services/stationService.js";
import { calculateDistance } from "../utils/index.js";
import { nycIso, mtaLocalTimeToIso } from "../utils/time.js";
import { ServiceDisruptionAnalyzer } from "../services/serviceDisruptions.js";
import {
  StandardResponse,
  ToolResponse,
  FindStationArgs,
  NextTrainsArgs,
  ServiceStatusArgs,
  SubwayAlertsArgs,
  StationTransfersArgs,
  NearestStationArgs,
  ServiceDisruptionsArgs,
  ElevatorEscalatorStatusArgs,
  EquipmentOutage,
  StationInfo,
  StationGroup
} from "../types/index.js";

/**
 * Standardizes tool responses into a consistent JSON structure.
 */
function createStandardResponse(data: any, message: string, isError = false): ToolResponse {
  const response: StandardResponse = {
    status: isError ? "error" : "success",
    data,
    message,
    metadata: {
      timestamp: Date.now(),
      // MTA terms: tell users the data may not be real time; don't present it as accurate or timely
      source: "MTA data feeds; may not be real time"
    }
  };

  return {
    content: [{
      type: "text",
      // Compact: the client's model reads this, and indentation costs tokens
      text: JSON.stringify(response)
    }],
    ...(isError && { isError: true })
  };
}

/**
 * Trips on a line in the live feeds (canceled ones excluded). null when there are none but a
 * feed is down, so "no trains" is only claimed when every feed answered.
 */
function liveTripsOnLine(data: any, line: string): number | null {
  const trips = (data?.entity ?? []).filter((e: any) => !e.isDeleted && e.tripUpdate?.trip &&
    !['CANCELED', 'DELETED'].includes(e.tripUpdate.trip.scheduleRelationship) &&
    routeMatchesLine(e.tripUpdate.trip.routeId, line)).length;
  return trips === 0 && (data?.feedStatus?.failedFeeds?.length ?? 1) > 0 ? null : trips;
}

/**
 * When a line normally runs, in the MTA's words (routes.txt), e.g. the B: "Trains operate,
 * weekdays only, ...". Lets a rider hear why there are no trains instead of "all normal".
 */
/** A line as riders say it: "B", "S", "SIR", "6 express". */
function lineName(line: string): string {
  const { line: name, express } = riderLine(line);
  return express ? `${name} express` : name;
}

function servicePattern(line: string): string | null {
  const { line: wanted, express } = riderLine(line);
  const descriptions = getRoutesData()
    .filter(route => riderLine(route.route_id).line === wanted && riderLine(route.route_id).express === express && route.route_desc)
    .map(route => wanted === 'S' ? `${route.route_long_name}: ${route.route_desc}` : route.route_desc);
  return descriptions.length > 0 ? descriptions.join(' ') : null;
}

export async function handleServiceDisruptions(args: ServiceDisruptionsArgs): Promise<ToolResponse> {
  try {
    const [alerts, data] = await Promise.all([
      getSubwayAlerts({ line: args.line, severity: args.severity, activeOnly: true }),
      args.line ? fetchMTAData().catch(() => null) : null
    ]);
    const analysis = ServiceDisruptionAnalyzer.analyze(args, alerts);
    const result: Record<string, unknown> = { ...analysis };
    const shortened = analysis.descriptionsShortened ? ' (descriptions shortened; pass line or location for the full text)' : '';
    let message = `Service disruption analysis for ${args.line || args.location || 'system'}${shortened}`;

    // No alerts doesn't mean trains are running: the B has none on weekends
    if (args.line) {
      const line = lineName(args.line);
      const running = liveTripsOnLine(data, args.line);
      result.trainsRunning = running;
      if (running === 0) {
        await ensureDataLoaded();
        if (analysis.systemStatus === 'normal') result.systemStatus = 'no_trains_reported';
        result.servicePattern = servicePattern(args.line);
        message = `No ${line} trains are currently reported by the MTA${result.servicePattern ? '; servicePattern says when the line normally runs' : ''}. ${analysis.counts.total} alert(s) in effect for the ${line}`;
      }
    }
    return createStandardResponse(result, message);
  } catch (error) {
    return createStandardResponse(null, "Service disruption analysis temporarily unavailable.", true);
  }
}

const BOROUGHS: Record<string, string> = { M: 'Manhattan', Bk: 'Brooklyn', Bx: 'Bronx', Q: 'Queens', SI: 'Staten Island' };

function complexAccessibility(stations: StationInfo[]): StationInfo['accessibility'] | null {
  if (stations.length === 0) return null;
  if (stations.every(s => s.accessibility === 'full')) return 'full';
  if (stations.some(s => s.accessibility !== 'none')) return 'partial';
  return 'none';
}

/** Station summary used by find_station / nearest_station / ambiguity responses. */
export function describeComplex(stopId: string, fallbackName: string) {
  const complex = getComplexStations(stopId);
  const info = getStationInfo(stopId);
  return {
    name: info?.name ?? fallbackName,
    stopIds: complex.length > 0 ? complex.map(s => s.stopId) : [stopId],
    lines: getComplexRoutes(stopId),
    borough: info ? BOROUGHS[info.borough] ?? info.borough : null,
    accessibility: complexAccessibility(complex),
    accessibilityNotes: accessibilityNotes(complex)
  };
}

/** e.g. "Accessible: L, N Q R W. Not accessible: 4 5 6" for a partly accessible complex. */
function accessibilityNotes(complex: StationInfo[]): string | null {
  const notes = complex.map(s => s.accessibilityNotes ? `${s.routes.join(' ')}: ${s.accessibilityNotes}` : null).filter(Boolean);
  const accessible = complex.filter(s => s.accessibility === 'full').map(s => s.routes.join(' '));
  const inaccessible = complex.filter(s => s.accessibility === 'none').map(s => s.routes.join(' '));
  if (accessible.length > 0 && inaccessible.length > 0) {
    notes.unshift(`Accessible: ${accessible.join(', ')}. Not accessible: ${inaccessible.join(', ')}`);
  }
  return notes.join('; ') || null;
}

const complexOf = (stopId: string) => getStationInfo(stopId)?.complexId;

export async function handleFindStation(args: FindStationArgs): Promise<ToolResponse> {
  await Promise.all([ensureDataLoaded(), ensureStationInfoLoaded()]);

  const stationQuery = args?.query?.trim() || "";
  if (!stationQuery) {
    return createStandardResponse(null, "Please provide a valid station name.", true);
  }

  try {
    const stopsData = getStopsData();
    const matches = StationMatcher.findBestMatches(stationQuery, stopsData);
    const groups = StationMatcher.groupByComplex(matches, complexOf);

    if (groups.length === 0) {
      return createStandardResponse({ query: stationQuery }, `No stations found matching "${stationQuery}". Try a different spelling or use partial names.`, true);
    }

    const stations = groups.map(group => ({
      ...describeComplex(group.stopIds[0], group.name),
      name: group.name,
      score: group.score,
      matchType: group.matchType
    }));

    const result = {
      searchQuery: stationQuery,
      stationsFound: stations.length,
      stations,
      timestamp: Date.now()
    };

    return createStandardResponse(
      result,
      `Found ${stations.length} stations matching "${stationQuery}"`
    );
  } catch (error) {
    return createStandardResponse(null, "Station search temporarily unavailable.", true);
  }
}

type ResolvedStation =
  | { kind: 'station'; name: string; parentIds: string[] }
  | { kind: 'ambiguous'; options: ReturnType<typeof describeComplex>[] }
  | { kind: 'not_found'; message: string };

/**
 * Resolve a rider's station name (or a stop_id) to one station complex.
 * Returns the choices instead when the name fits several separate stations.
 */
function resolveStation(query: string, stopId: string, line?: string): ResolvedStation {
  if (stopId) {
    const parent = parentStop(stopId);
    if (!parent) return { kind: 'not_found', message: `No station with stop_id "${stopId}"` };
    return { kind: 'station', name: parent.stop_name, parentIds: complexParents([stopId]) };
  }

  const candidates = stationCandidates(query, line);
  if (candidates.length === 0) return { kind: 'not_found', message: `No stations found matching "${query}"` };
  if (candidates.length > 1) {
    return { kind: 'ambiguous', options: candidates.map(c => describeComplex(c.stopIds[0], c.name)) };
  }
  return { kind: 'station', name: candidates[0].name, parentIds: complexParents(candidates[0].stopIds) };
}

const parentStop = (stopId: string) =>
  getStopsData().find(stop => stop.stop_id === stopId && stop.location_type === '1');

/** Every station ID in the complex these IDs belong to (the IDs themselves without the station list). */
function complexParents(stopIds: string[]): string[] {
  const complex = getComplexStations(stopIds[0]);
  return complex.length > 0 ? complex.map(s => s.stopId) : stopIds;
}

/** The station complexes a rider's name could mean, best first. Empty when nothing matches. */
function stationCandidates(query: string, line?: string): StationGroup[] {
  const matches = StationMatcher.findBestMatches(query, getStopsData());
  if (matches.length === 0) return [];

  // With a line, pick among the stations it serves, even if another station's name fits the
  // query better: "57 st" + N is 57 St-7 Av (not 57 St), "5 av" + E is 5 Av/53 St (not 5 Av)
  const onLine = line
    ? matches.filter(m => getComplexStations(m.stop_id).some(s => stationServesLine(s, line)))
    : [];
  const pool = onLine.length > 0 ? onLine : matches;

  // Best-scoring matches, plus any major hub the name matched ("14th st" should also offer
  // 14 St-Union Sq, "42nd st" Grand Central-42 St), plus stations whose name starts with the
  // query's words ("57 st" also offers 57 St-7 Av, "23rd st" 23 St-Baruch College)
  const prefix = `${StationMatcher.normalizeStationName(query)} `;
  const topScore = pool[0].score;
  const shortlist = pool.filter(m =>
    m.score === topScore || m.isHub || StationMatcher.normalizeStationName(m.stop_name).startsWith(prefix)
  );
  return StationMatcher.groupByComplex(shortlist, complexOf);
}

type Destination = { name: string; parentIds: string[] };

/**
 * The stations a rider's destination could mean, or a message when there are none. Unlike the
 * boarding station there is no "which 23 St?" question: next_trains keeps only the ones a train
 * from the boarding station actually stops at.
 */
function resolveDestinations(query: string, stopId: string): Destination[] | string {
  if (stopId) {
    const parent = parentStop(stopId);
    return parent ? [{ name: parent.stop_name, parentIds: complexParents([stopId]) }] : `No station with stop_id "${stopId}"`;
  }
  const candidates = stationCandidates(query);
  return candidates.length > 0
    ? candidates.map(c => ({ name: c.name, parentIds: complexParents(c.stopIds) }))
    : `No stations found matching "${query}"`;
}

type TrainPosition = {
  status: 'stopped_at' | 'approaching' | 'in_transit_to' | 'departed';
  station: string;
  asOf: string;
  secondsAgo: number;
};

const POSITION_CLOCK_SKEW_MS = 60 * 1000;

/**
 * Where the MTA last reported a train, and how many stops it still has to make to reach the
 * rider's station (`calls[boardingIndex]`; `calls` are the station stops left on its trip).
 * As the feeds behaved on 2026-11-30:
 * - Numbered lines and the L say stopped at / approaching / heading to the trip's next stop.
 * - The other lettered lines and the SIR only say which station the train last stopped at;
 *   once it leaves, that station is no longer among the trip's stops: reported as "departed".
 * - On those lines, trips that have not left their terminal carry a placeholder (no status and
 *   no stop sequence, timestamped with the scheduled departure): not a position.
 * Returns null when the report contradicts the prediction (a train already past the station).
 */
function trainPosition(vehicle: any, calls: any[], boardingIndex: number, now: number): { position: TrainPosition; stopsAway?: number } | null {
  if (!vehicle?.stopId || !isKnownStop(vehicle.stopId) || boardingIndex < 0) return null;
  const reportedAt = Number(vehicle.timestamp) * 1000;
  if (!Number.isFinite(reportedAt) || reportedAt <= 0 || reportedAt - now > POSITION_CLOCK_SKEW_MS) return null;
  // GTFS-realtime: a missing status means "in transit to", but only together with a stop sequence
  const reported = vehicle.currentStatus ?? (vehicle.currentStopSequence != null ? 'IN_TRANSIT_TO' : null);
  if (!['STOPPED_AT', 'INCOMING_AT', 'IN_TRANSIT_TO'].includes(reported)) return null;

  const at = calls.findIndex(call => call.stopId === vehicle.stopId);
  if (at > boardingIndex) return null;

  let status: TrainPosition['status'];
  let stopsAway: number | undefined;
  if (reported === 'STOPPED_AT') {
    status = at === -1 ? 'departed' : 'stopped_at';
    stopsAway = at === -1 ? boardingIndex + 1 : boardingIndex - at;
  } else {
    status = reported === 'INCOMING_AT' ? 'approaching' : 'in_transit_to';
    // Heading to a stop the trip no longer lists: the position stands, the count can't be made
    stopsAway = at === -1 ? undefined : boardingIndex - at + 1;
  }
  return {
    position: {
      status,
      station: getStationInfo(vehicle.stopId)?.name ?? getStopName(vehicle.stopId),
      asOf: nycIso(reportedAt),
      secondsAgo: Math.max(0, Math.round((now - reportedAt) / 1000))
    },
    ...(stopsAway !== undefined && { stopsAway })
  };
}

function ambiguousResponse(query: string, options: ReturnType<typeof describeComplex>[], extra: Record<string, unknown> = {}) {
  return createStandardResponse(
    { query, ambiguous: true, options, ...extra },
    `"${query}" matches ${options.length} different stations. Ask the rider which one, then call again with its stop_id (or pass line).`
  );
}

export async function handleNextTrains(args: NextTrainsArgs): Promise<ToolResponse> {
  await Promise.all([ensureDataLoaded(), ensureStationInfoLoaded()]);

  const stationQuery = args?.station?.trim() || "";
  const stopIdRaw = args?.stop_id?.trim().toUpperCase() || "";
  const stopIdArg = stopIdRaw.replace(/[NS]$/, '');
  // A platform ID ("635N") means that platform's trains only; station IDs never end in N/S
  const platform = stopIdRaw !== stopIdArg ? stopIdRaw : null;
  if (!stationQuery && !stopIdArg) {
    return createStandardResponse(null, "Please provide a station name or stop_id.", true);
  }
  const toQuery = args?.to?.trim() || "";
  const toStopId = (args?.to_stop_id?.trim().toUpperCase() || "").replace(/[NS]$/, '');

  try {
    const resolved = resolveStation(stationQuery, stopIdArg, args.line);
    if (resolved.kind === 'not_found') {
      return createStandardResponse({ query: stopIdArg || stationQuery }, resolved.message, true);
    }
    if (resolved.kind === 'ambiguous') {
      return ambiguousResponse(stationQuery, resolved.options, { arrivals: [], count: 0 });
    }
    const { name: stationName, parentIds } = resolved;

    const parentIdSet = new Set(parentIds);

    // "to": keep only trains that also stop at the rider's destination (no transfers)
    const toLabel = toStopId || toQuery;
    let destinations: Destination[] | null = null;
    if (toLabel) {
      const found = resolveDestinations(toQuery, toStopId);
      if (typeof found === 'string') {
        return createStandardResponse({ query: toLabel }, `Destination not found. ${found}`, true);
      }
      destinations = found.filter(d => !d.parentIds.some(id => parentIdSet.has(id)));
      if (destinations.length === 0) {
        return createStandardResponse({ query: toLabel }, `The destination "${toLabel}" is ${stationName}, the station the rider is leaving from.`, true);
      }
    }
    // As the rider said it; a stop ID is shown as its station's name
    const toName = toStopId && destinations ? destinations[0].name : `"${toQuery}"`;
    const destinationOf = new Map<string, Destination>();
    for (const destination of destinations ?? []) {
      for (const id of destination.parentIds) destinationOf.set(id, destination);
    }
    // Per arrival: which destination station the train reaches and when (ms, null = no prediction)
    const reach = new Map<any, { destination: Destination; at: number | null }>();

    const data = await fetchMTAData();
    const arrivals: any[] = [];
    const now = Date.now();
    const PAST_GRACE_MS = 30 * 1000;
    // Trains that could be boarded here, before the destination filter
    let boardable = 0;

    const vehicles = new Map<string, any>();
    for (const entity of data.entity || []) {
      const tripId = entity.vehicle?.trip?.tripId;
      if (tripId && !entity.isDeleted) vehicles.set(tripId, entity.vehicle);
    }

    for (const entity of data.entity || []) {
      if (entity.isDeleted || !entity.tripUpdate) continue;
      const trip = entity.tripUpdate.trip;
      if (!trip || ['CANCELED', 'DELETED'].includes(trip.scheduleRelationship)) continue;
      if (args.line && !routeMatchesLine(trip.routeId, args.line)) continue;

      const updates: any[] = entity.tripUpdate.stopTimeUpdate || [];
      // Where riders get off: the last update that is a station (see isKnownStop)
      const servedStops = updates.filter(u => u.scheduleRelationship !== 'SKIPPED');
      const terminal = [...servedStops].reverse().find(u => isKnownStop(u.stopId)) ?? servedStops[servedStops.length - 1];
      const terminalInfo = terminal?.stopId ? getStationInfo(terminal.stopId) : undefined;
      // The station stops the train still makes, in order
      const calls = servedStops.filter(u => u.stopId && isKnownStop(u.stopId));
      // NYCT extension: true = a real train has been dispatched on this trip;
      // false = a schedule placeholder that may not run as shown
      const confirmed = Boolean(trip['.nyctTripDescriptor']?.isAssigned);

      for (const update of updates) {
        if (!update.stopId || ['SKIPPED', 'NO_DATA'].includes(update.scheduleRelationship)) continue;
        if (platform && update.stopId !== platform) continue;
        const base = update.stopId.replace(/[NS]$/, '');
        if (!parentIdSet.has(base)) continue;
        // The train ends its run here — nothing to board
        if (update === terminal) continue;

        const t = update.arrival?.time ?? update.departure?.time;
        const arrivalTimestamp = t ? Number(t) * 1000 : null;
        if (arrivalTimestamp === null || !Number.isFinite(arrivalTimestamp)) continue;
        if (arrivalTimestamp < now - PAST_GRACE_MS) continue;
        boardable++;

        const boardingIndex = calls.indexOf(update);
        let to: Record<string, unknown> | undefined;
        let reached: { destination: Destination; at: number | null } | undefined;
        if (destinations) {
          const later = boardingIndex < 0 ? [] : calls.slice(boardingIndex + 1);
          const hops = later.findIndex(call => destinationOf.has(call.stopId.replace(/[NS]$/, '')));
          if (hops === -1) continue;
          const stop = later[hops];
          const reachTime = Number(stop.arrival?.time ?? stop.departure?.time) * 1000;
          const at = Number.isFinite(reachTime) && reachTime >= arrivalTimestamp ? reachTime : null;
          reached = { destination: destinationOf.get(stop.stopId.replace(/[NS]$/, ''))!, at };
          to = {
            station: getStationInfo(stop.stopId)?.name ?? getStopName(stop.stopId),
            stopId: stop.stopId,
            stops: hops + 1,
            ...(at !== null && {
              arrivalTime: nycIso(at),
              minutesAway: Math.max(0, Math.round((at - now) / 60000)),
              rideMinutes: Math.round((at - arrivalTimestamp) / 60000)
            })
          };
        }
        // Only dispatched trains have a position; placeholders have nothing to locate
        const located = confirmed ? trainPosition(vehicles.get(trip.tripId), calls, boardingIndex, now) : null;

        // Line as riders know it ("S", "SIR", "6"); the feed's route ID only when it differs
        const { line, express } = riderLine(trip.routeId);
        const arrival = {
          line,
          ...(express && { express: true }),
          ...(line !== trip.routeId && { routeId: trip.routeId }),
          direction: directionLabel(update.stopId),
          destination: terminal?.stopId ? getStopName(terminal.stopId) : 'Unknown destination',
          destinationBorough: terminalInfo ? BOROUGHS[terminalInfo.borough] ?? null : null,
          arrivalTime: nycIso(arrivalTimestamp),
          minutesAway: Math.max(0, Math.round((arrivalTimestamp - now) / 60000)),
          arrivalTimestamp,
          station: getStationInfo(base)?.name ?? stationName,
          stopId: update.stopId,
          tripId: trip.tripId,
          confirmed,
          ...located,
          ...(to && { to })
        };
        if (reached) reach.set(arrival, reached);
        arrivals.push(arrival);
      }
    }
    arrivals.sort((a, b) => a.arrivalTimestamp - b.arrivalTimestamp);

    // Direction: the MTA platform label ("Uptown", "Manhattan"), the train's destination
    // ("coney island") or its borough ("bronx"). If nothing matches, show every direction.
    const labelsSeen = arrivals.map(a => a.direction).filter(Boolean);
    const availableDirections = [...new Set(labelsSeen.length > 0
      ? labelsSeen
      : parentIds.flatMap(id => [directionLabel(`${id}N`), directionLabel(`${id}S`)]).filter(Boolean))] as string[];

    const notes: string[] = [];
    let shown = arrivals;
    const direction = args.direction?.trim() ?? '';
    const wanted = normalizeDirection(direction);
    if (wanted) {
      // "N"/"south" pick the platform direction only; as text, "n" would match nearly every destination
      const byName = !compassDirection(direction);
      const startsWord = (text: string | null) => ` ${(text ?? '').toLowerCase()}`.includes(` ${wanted}`);
      const matching = arrivals.filter(a =>
        directionMatches(a.stopId, direction) ||
        (byName && (startsWord(a.destination) || startsWord(a.destinationBorough)))
      );
      if (matching.length > 0 || !byName) {
        shown = matching;
        if (matching.length === 0) notes.push(`No upcoming trains match "${direction}" at this station right now.`);
      } else if (arrivals.length > 0) {
        notes.push(`No upcoming trains match "${direction}" (directions here: ${availableDirections.join(', ')}); showing all directions.`);
      }
    }

    if (args.line && arrivals.length === 0) {
      const complex = getComplexStations(parentIds[0]);
      if (complex.length > 0 && !complex.some(s => stationServesLine(s, args.line!))) {
        notes.push(`The ${args.line.toUpperCase()} isn't a daytime line at ${stationName} (daytime lines: ${getComplexRoutes(parentIds[0]).join(' ')}); night and weekend service can differ.`);
      }
    }
    const lineLabel = args.line ? `${args.line.toUpperCase()} ` : '';
    if (arrivals.length === 0 && destinations && boardable > 0) {
      notes.push(`None of the upcoming ${lineLabel}trains the MTA reports at ${stationName} also stops at ${toName} (stations considered: to.stations). The trip may need a transfer (station_transfers lists the connecting lines), or that service may not be running now.`);
    } else if (arrivals.length === 0) {
      notes.push(`No upcoming ${lineLabel}trains are currently reported by the MTA for this station. Check service alerts (service_disruptions).`);
    }

    const limit = Math.min(Math.max(Math.trunc(args.limit ?? 5) || 5, 1), 10);
    const listed = shown.slice(0, limit);
    const result: Record<string, unknown> = {
      station: stationName,
      stopIds: parentIds,
      lines: getComplexRoutes(parentIds[0]),
      availableDirections,
      arrivals: listed,
      count: listed.length
    };
    if (destinations) {
      // The destination stations the listed trains reach; with no trains, every station the name fits
      const reachedStations = [...new Set(listed.map(a => reach.get(a)!.destination))];
      result.to = {
        query: toLabel,
        stations: (reachedStations.length > 0 ? reachedStations : destinations).map(d => describeComplex(d.parentIds[0], d.name))
      };
      if (reachedStations.length > 1) {
        notes.push(`${toName} fits ${reachedStations.length} different stations these trains stop at (to.stations); each arrival's to.station and to.stopId say which one it reaches. If the rider means one of them, call again with its stop ID as to_stop_id.`);
      }
      // A local that leaves first can arrive after the express behind it
      const first = listed[0];
      const firstAt = first ? reach.get(first)!.at : null;
      const quickest = listed
        .filter(a => reach.get(a)!.destination === reach.get(first)!.destination && reach.get(a)!.at !== null)
        .sort((a, b) => reach.get(a)!.at! - reach.get(b)!.at!)[0];
      if (quickest && quickest !== first && firstAt !== null && firstAt - reach.get(quickest)!.at! >= 60000) {
        notes.push(`The first train to leave is not the first to arrive: the ${quickest.express ? `${quickest.line} express` : quickest.line} leaving in ${quickest.minutesAway} min reaches ${quickest.to.station} in ${quickest.to.minutesAway} min, the first train listed in ${first.to.minutesAway} min.`);
      }
    }
    if (data.feedStatus?.failedFeeds?.length) {
      result.unavailableFeeds = data.feedStatus.failedFeeds;
    }
    if (data.feedStatus?.staleFeeds?.length) {
      result.staleFeeds = data.feedStatus.staleFeeds;
      notes.push(`Some MTA feeds are unavailable; cached predictions up to five minutes old are included (${data.feedStatus.staleFeeds.join(', ')}).`);
    }
    if (notes.length > 0) result.note = notes.join(' ');

    return createStandardResponse(result, destinations
      ? `Found ${result.count} upcoming trains from ${stationName} that also stop at ${toName}`
      : `Found ${result.count} upcoming trains for ${stationName}`);
  } catch (error) {
    return createStandardResponse(null, "Train arrival data temporarily unavailable.", true);
  }
}

export async function handleServiceStatus(args: ServiceStatusArgs): Promise<ToolResponse> {
  try {
    const line = args.line?.trim().toUpperCase();
    const [data, alerts] = await Promise.all([
      fetchMTAData(),
      getSubwayAlerts({ line, activeOnly: true })
    ]);

    const trips = (data.entity || []).filter((e: any) => !e.isDeleted && e.tripUpdate?.trip &&
      !['CANCELED', 'DELETED'].includes(e.tripUpdate.trip.scheduleRelationship) &&
      (!line || routeMatchesLine(e.tripUpdate.trip.routeId, line)));

    const result: Record<string, unknown> = {
      line: line || null,
      activeTrips: trips.length,
      activeAlerts: alerts.length,
      topAlerts: alerts.slice(0, 3).map(a => ({ header: a.header, severity: a.severity, alertType: a.alertType, affectedLines: riderLines(a.affectedLines) })),
      unavailableFeeds: data.feedStatus?.failedFeeds ?? [],
      staleFeeds: data.feedStatus?.staleFeeds ?? []
    };

    // Also in data.note (like next_trains): clients that read only data still see them
    const notes: string[] = [];
    if (alerts.length > 3) {
      notes.push(`Showing the 3 most severe of ${alerts.length} alerts; subway_alerts lists them all.`);
    }
    if (line && liveTripsOnLine(data, line) === 0) {
      await ensureDataLoaded();
      result.servicePattern = servicePattern(line);
      notes.push(`No ${lineName(line)} trains are currently reported by the MTA${result.servicePattern ? '; servicePattern says when the line normally runs' : ''}.`);
    }
    if (notes.length > 0) result.note = notes.join(' ');
    const message = `Service status for ${line ? `the ${line} line` : 'the system'}${notes.length > 0 ? `: ${notes.join(' ')}` : ''}`;
    return createStandardResponse(result, message);
  } catch (error) {
    return createStandardResponse(null, "Service status temporarily unavailable.", true);
  }
}

export async function handleSubwayAlerts(args: SubwayAlertsArgs): Promise<ToolResponse> {
  try {
    const alerts = await getSubwayAlerts({
      line: args.line,
      activeOnly: args.active_only ?? true,
      severity: args.severity,
      category: args.category
    });

    const MAX_ALERTS = 15;
    const result = {
      total: alerts.length,
      returned: Math.min(alerts.length, MAX_ALERTS),
      alerts: alerts.slice(0, MAX_ALERTS).map(a => ({
        header: a.header,
        description: a.description,
        alertType: a.alertType,
        severity: a.severity,
        category: a.category,
        affectedLines: riderLines(a.affectedLines),
        isActive: a.isActive,
        activePeriod: a.activePeriod && {
          start: a.activePeriod.start ? nycIso(a.activePeriod.start) : null,
          end: a.activePeriod.end ? nycIso(a.activePeriod.end) : null
        },
        updatedAt: a.updatedAt ? nycIso(a.updatedAt) : null
      }))
    };

    return createStandardResponse(result, `Found ${result.total} alerts for ${args.line || 'system'}${result.total > result.returned ? ` (showing ${result.returned} most severe)` : ''}`);
  } catch (error) {
    return createStandardResponse(null, "Subway alerts temporarily unavailable.", true);
  }
}

export async function handleStationTransfers(args: StationTransfersArgs): Promise<ToolResponse> {
  await Promise.all([ensureDataLoaded(), ensureStationInfoLoaded()]);
  const stationQuery = args?.station?.trim() || "";
  const stopId = args?.stop_id?.trim().toUpperCase().replace(/[NS]$/, '') || '';
  if (!stationQuery && !stopId) {
    return createStandardResponse(null, "Please provide a station name or stop_id.", true);
  }

  try {
    const resolved = resolveStation(stationQuery, stopId, args.line);
    if (resolved.kind === 'not_found') {
      return createStandardResponse({ query: stationQuery }, resolved.message, true);
    }
    if (resolved.kind === 'ambiguous') {
      return ambiguousResponse(stationQuery, resolved.options);
    }

    // Everything in the complex, plus any transfers.txt partners outside it
    const connectedIds = new Set(resolved.parentIds);
    for (const t of getTransfersData()) {
      if (connectedIds.has(t.from_stop_id)) connectedIds.add(t.to_stop_id);
      if (connectedIds.has(t.to_stop_id)) connectedIds.add(t.from_stop_id);
    }

    const connections = [...connectedIds].map(id => ({
      name: getStationInfo(id)?.name ?? getStopName(id),
      stopId: id,
      lines: getStationInfo(id)?.routes ?? []
    }));

    const result = {
      station: resolved.name,
      lines: sortRoutes([...new Set(connections.flatMap(c => c.lines))]),
      connections
    };

    return createStandardResponse(result, `${resolved.name}: ${result.lines.length} lines across ${connections.length} connected platforms`);
  } catch (error) {
    return createStandardResponse(null, "Transfer information temporarily unavailable.", true);
  }
}

export async function handleNearestStation(args: NearestStationArgs): Promise<ToolResponse> {
  await Promise.all([ensureDataLoaded(), ensureStationInfoLoaded()]);
  if (args?.lat === undefined || args?.lon === undefined) {
    return createStandardResponse(null, "GPS coordinates (lat/lon) are required.", true);
  }
  if (!Number.isFinite(args.lat) || !Number.isFinite(args.lon) || Math.abs(args.lat) > 90 || Math.abs(args.lon) > 180) {
    return createStandardResponse(null, "Please provide valid GPS coordinates: latitude -90 to 90, longitude -180 to 180.", true);
  }

  try {
    const stopsData = getStopsData();
    const radius = args.radius && args.radius > 0 ? args.radius : 1000;
    const limit = Math.min(Math.max(Math.trunc(args.limit ?? 5) || 5, 1), 20);

    // Nearest platform per complex, so Union Sq shows up once, not three times
    const byComplex = new Map<string, { stopId: string; stopName: string; distance: number; lat: number; lon: number }>();
    for (const stop of stopsData) {
      if (stop.location_type !== '1' || !stop.stop_lat || !stop.stop_lon) continue;
      const lat = Number(stop.stop_lat), lon = Number(stop.stop_lon);
      const distance = Math.round(calculateDistance(args.lat, args.lon, lat, lon));

      const key = complexOf(stop.stop_id) ?? stop.stop_id;
      const existing = byComplex.get(key);
      if (!existing || distance < existing.distance) {
        byComplex.set(key, { stopId: stop.stop_id, stopName: stop.stop_name, distance, lat, lon });
      }
    }

    let candidates = [...byComplex.values()].sort((a, b) => a.distance - b.distance);
    if (args.accessible_only) {
      candidates = candidates.filter(s => {
        const accessibility = complexAccessibility(getComplexStations(s.stopId));
        return accessibility === 'full' || accessibility === 'partial';
      });
    }
    if (args.service_filter?.length) {
      candidates = candidates.filter(s =>
        args.service_filter!.some(line => getComplexStations(s.stopId).some(st =>
          stationServesLine(st, line) && (!args.accessible_only || st.accessibility !== 'none')))
      );
    }

    const nearby = candidates
      .filter(s => s.distance <= radius)
      .slice(0, limit)
      .map(s => ({
        ...describeComplex(s.stopId, s.stopName),
        stopId: s.stopId,
        distance: s.distance,
        coordinates: { lat: s.lat, lon: s.lon }
      }));

    // Nothing in range: say how far the closest (matching) station is, or that the coordinates are off
    let hint = '';
    const closest = candidates[0];
    if (nearby.length === 0 && closest) {
      const name = getStationInfo(closest.stopId)?.name ?? closest.stopName;
      hint = closest.distance > 50000
        ? `. The closest station is ${Math.round(closest.distance / 1000)} km away — check the coordinates (New York City is around lat 40.7, lon -74.0)`
        : `. The closest is ${name} (stopId ${closest.stopId}), ${closest.distance}m away`;
    }
    return createStandardResponse(nearby, `Found ${nearby.length} stations within ${radius}m${hint}`);
  } catch (error) {
    return createStandardResponse(null, "Nearest station search temporarily unavailable.", true);
  }
}

export async function handleElevatorEscalatorStatus(args: ElevatorEscalatorStatusArgs): Promise<ToolResponse> {
  try {
    const [allOutages, equipmentList] = await Promise.all([fetchEquipmentOutages(), fetchEquipmentList()]);
    const equipmentById = new Map<string, any>(equipmentList.map((e: any) => [e.equipmentno, e]));
    let filtered: EquipmentOutage[] = allOutages;

    const outageType = args.outage_type ?? 'current';
    if (outageType === 'current') filtered = filtered.filter(item => item.isupcomingoutage !== 'Y');
    if (outageType === 'upcoming') filtered = filtered.filter(item => item.isupcomingoutage === 'Y');

    if (args.equipment_type === 'elevator') filtered = filtered.filter(item => item.equipmenttype === 'EL');
    if (args.equipment_type === 'escalator') filtered = filtered.filter(item => item.equipmenttype === 'ES');

    // Normalize both sides so "union square" / "34th st" match "14 St-Union Sq" / "34 St-Herald Sq",
    // and match at a word start so "25th st" doesn't match "125 St"
    const stationQuery = args.station?.trim() ? ` ${StationMatcher.normalizeStationName(args.station)}` : null;
    const atStation = (name: string | undefined) =>
      stationQuery !== null && ` ${StationMatcher.normalizeStationName(name ?? '')}`.includes(stationQuery);
    if (stationQuery) {
      filtered = filtered.filter(item => atStation(item.station));
    }

    if (args.ada_only) {
      filtered = filtered.filter(item => item.ADA === 'Y');
    }

    const MAX_OUTAGES = 25;
    const outages = filtered.slice(0, MAX_OUTAGES).map(item => ({
      station: item.station,
      lines: item.trainno,
      equipment: item.equipmenttype === 'EL' ? 'Elevator' : 'Escalator',
      equipmentId: item.equipment,
      serving: item.serving,
      ada: item.ADA === 'Y',
      status: item.isupcomingoutage === 'Y' ? 'Upcoming Work' : 'Currently Out',
      reason: item.reason,
      // The MTA gives New York local times as "MM/DD/YYYY hh:mm:ss PM"; same ISO form as other tools
      outageStart: mtaLocalTimeToIso(item.outagedate) ?? item.outagedate,
      estimatedReturn: mtaLocalTimeToIso(item.estimatedreturntoservice) ?? (item.estimatedreturntoservice || null),
      alternativeRoute: equipmentById.get(item.equipment)?.alternativeroute || null
    }));

    const result: Record<string, unknown> = { total: filtered.length, returned: outages.length, outages };
    let message = `Found ${filtered.length} equipment outages${filtered.length > outages.length ? ` (showing ${outages.length})` : ''}`;

    // What the MTA has at the matching stations, so "no outages" isn't mistaken for "elevators
    // working" at a station that has none (skipped if the equipment list couldn't be fetched)
    if (stationQuery && equipmentList.length > 0) {
      const listed = new Map<string, { station: string; lines: string; elevators: number; escalators: number }>();
      for (const e of equipmentList) {
        if (e.isactive !== 'Y' || !atStation(e.station)) continue;
        const key = `${e.station}|${e.trainno}`;
        const entry = listed.get(key) ?? { station: e.station, lines: e.trainno, elevators: 0, escalators: 0 };
        if (e.equipmenttype === 'EL') entry.elevators++;
        if (e.equipmenttype === 'ES') entry.escalators++;
        listed.set(key, entry);
      }
      result.equipmentListed = [...listed.values()];
      message = listed.size === 0
        ? `No elevators or escalators are listed at any station matching "${args.station}": the station may have none (not accessible), or the name may differ`
        : `${message} at stations matching "${args.station}"; equipmentListed shows each station's elevators and escalators (stations not listed have none)`;
    }

    return createStandardResponse(result, message);
  } catch (error) {
    return createStandardResponse(null, "Elevator and escalator status temporarily unavailable.", true);
  }
}
