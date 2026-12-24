# Where's My Train? — MCP Server (NYC Subway)

Ask your agent about NYC subway arrivals, delays, and elevators.

**First, copy this message and send it to your agent.**

```text
Connect to this MCP server so you can check the NYC subway for me.
https://whereismytrainmcp-production.up.railway.app/mcp
```

<picture>
  <source media="(prefers-reduced-motion: reduce)" srcset="assets/arrival-times.svg?frame=still#still">
  <img src="assets/arrival-times.svg" alt="Example. When’s the next downtown Q at Union Square? The next trains arrive in 3, 8, and 14 minutes.">
</picture>

<details>
<summary><strong>Need to connect manually?</strong></summary>

Using Instinct, Muse, Dot, Claude, or ChatGPT? Remote MCP support varies by app and plan.

If your app supports custom MCP servers, add this URL using Streamable HTTP. No API key required.

```text
https://whereismytrainmcp-production.up.railway.app/mcp
```

For Claude Code, run

```bash
claude mcp add --transport http where-is-my-train https://whereismytrainmcp-production.up.railway.app/mcp
```

</details>

> Data from MTA feeds, served from this project's own server. It **may not be real time**, and may be inaccurate or incomplete. Personal use only. Not affiliated with, endorsed, or licensed by the MTA. Provided “as is”.

**Listed by [BetaNYC](https://beta.nyc)**, a New York civic organization, among other NYC subway MCP servers: ["The broadest of these."](https://betanyc.github.io/mta-mcp/#other-servers)

## Ask your agent things like

- "When's the next uptown 6 at Union Square?"
- "Which train gets me from Union Square to Grand Central?"
- "Where's the next Manhattan-bound L? I'm at Bedford."
- "Next Manhattan-bound L from Bedford?"
- "Is the 2 train running OK right now?"
- "Is the elevator working at 34th St?"
- "Nearest accessible station to the Empire State Building?"
- "Any weekend service changes on the L?"

If a name fits several stations ("23rd St"), your agent gets the options and can ask which one.

## Tools

| Tool | What it does |
|---|---|
| `next_trains` | Predicted arrivals by station or stop ID, filtered by line, direction, or destination (direct trains only), with where each train was last reported |
| `service_disruptions` | Is service disrupted right now — by line, area, or system-wide |
| `subway_alerts` | Official MTA alerts, current or upcoming |
| `service_status` | Quick snapshot: trains running and top alerts |
| `nearest_station` | Stations near a location, with lines and accessibility |
| `find_station` | Station search by name |
| `station_transfers` | Every line reachable at a station |
| `elevator_and_escalator_status` | Current and upcoming outages, with MTA detours |

## Data

- **Arrivals:** MTA GTFS-realtime feeds (protobuf), cached for 30 seconds, so predictions may lag the MTA. `confirmed: true` means the MTA has assigned a train to the trip. If a feed fails, predictions up to five minutes old may be returned with `staleFeeds` and a warning. Older feeds are rejected; canceled trips and skipped stops are excluded.
- **Train positions:** from the same feeds: the station where the MTA last reported each dispatched train and when (`position`, `stopsAway`). Some lines only report the last station a train stopped at. Trains that haven't started their trip have no position.
- **Destinations:** `to` keeps trains whose remaining stops include the destination, so it finds one-seat rides, not trips with a transfer.
- **Alerts:** MTA service alerts, with the MTA's own type and severity. Cached for 30 seconds.
- **Elevators:** MTA elevator and escalator outage feeds, cached for 30 seconds. Equipment counts describe installed equipment, not a guarantee of an accessible route.
- **Stations:** MTA static GTFS plus the [MTA Subway Stations](https://data.ny.gov/resource/39hk-dx4f) list for complexes, directions, and accessibility.

## Run locally

Requires Node.js 22+.

```bash
git clone https://github.com/sasabasara/where_is_my_train_mcp.git
cd where_is_my_train_mcp
npm install
npm run build
npm start        # http://localhost:3000/mcp
npm test         # unit tests
```

Tests include local HTTP/MCP integration checks and require permission to listen on localhost.
For an optional read-only audit against MTA data and the hosted server, run `node scripts/audit-live.mjs` after building. It checks every station, compares arrivals with independently decoded feeds, and writes its results to `.dev_docs/audit-results.json`.

The hosted server uses in-memory MCP sessions and currently requires a single instance. Request logs omit GPS coordinates from `nearest_station` calls.

## License

MIT
