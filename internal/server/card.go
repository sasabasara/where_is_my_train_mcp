package server

import "os"

// healthBody is the answer to GET /.
func healthBody() any {
	type endpoints struct {
		MCP        string `json:"mcp"`
		ServerCard string `json:"serverCard"`
	}
	return struct {
		Status    string    `json:"status"`
		Name      string    `json:"name"`
		Version   string    `json:"version"`
		Endpoints endpoints `json:"endpoints"`
	}{"ok", ServerName, Version, endpoints{"/mcp", "/.well-known/mcp/server-card.json"}}
}

type cardItem struct {
	URI         string `json:"uri,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// cardTools are the one-line tool summaries of the server card (shorter than
// the descriptions tools/list gives the model). Following the MTA's terms,
// none of them calls the data "live" or "real-time".
var cardTools = []cardItem{
	{Name: "find_station", Description: "Search for subway stations by name, with stop IDs, daytime lines, and accessibility"},
	{Name: "next_trains", Description: "Predicted train arrivals at a station from MTA feeds (may not be real time): line, direction, destination, and predicted arrival time"},
	{Name: "service_status", Description: "Quick service snapshot for the whole system or one line: trains running, alerts in effect, and the most severe alerts"},
	{Name: "subway_alerts", Description: "Official MTA subway service alerts, most severe first, with alert type, severity, affected lines, and active period"},
	{Name: "station_transfers", Description: "Lines a rider can reach at a station without leaving the system"},
	{Name: "nearest_station", Description: "Find the subway stations closest to GPS coordinates, with daytime lines and accessibility"},
	{Name: "service_disruptions", Description: "Is subway service disrupted right now? Overall status, counts by severity, and each disruption with affected lines and stations"},
	{Name: "elevator_and_escalator_status", Description: "Elevator and escalator outages at subway stations, with estimated return and the MTA's suggested alternative route"},
}

// serverCard is the answer to GET /.well-known/mcp/server-card.json. The
// public address comes from Railway's environment, or the local port.
func serverCard() any {
	baseURL := "http://localhost:" + listenPort()
	if domain := os.Getenv("RAILWAY_PUBLIC_DOMAIN"); domain != "" {
		baseURL = "https://" + domain
	}

	type transport struct {
		Type     string `json:"type"`
		Endpoint string `json:"endpoint"`
	}
	type authentication struct {
		Required bool `json:"required"`
	}
	type configSchema struct {
		Type       string   `json:"type"`
		Properties struct{} `json:"properties"`
		Required   []string `json:"required"`
	}
	type capabilities struct {
		Tools     []cardItem `json:"tools"`
		Prompts   []cardItem `json:"prompts"`
		Resources []cardItem `json:"resources"`
	}

	caps := capabilities{Tools: cardTools, Prompts: []cardItem{}, Resources: []cardItem{}}
	for _, p := range protocol.Prompts {
		caps.Prompts = append(caps.Prompts, cardItem{Name: p.Name, Description: p.Description})
	}
	for _, r := range protocol.Resources {
		caps.Resources = append(caps.Resources, cardItem{URI: r.URI, Name: r.Name, Description: r.Description})
	}

	return struct {
		Name           string         `json:"name"`
		Description    string         `json:"description"`
		Version        string         `json:"version"`
		URL            string         `json:"url"`
		Homepage       string         `json:"homepage"`
		License        string         `json:"license"`
		Transport      transport      `json:"transport"`
		Authentication authentication `json:"authentication"`
		ConfigSchema   configSchema   `json:"configSchema"`
		Capabilities   capabilities   `json:"capabilities"`
	}{
		Name:           ServerName,
		Description:    "NYC Subway MCP server providing train arrivals, service alerts, and station information from MTA data feeds (may not be real time).",
		Version:        Version,
		URL:            baseURL,
		Homepage:       "https://github.com/sasabasara/where_is_my_train_mcp",
		License:        "MIT",
		Transport:      transport{"streamable-http", baseURL + "/mcp"},
		Authentication: authentication{false},
		ConfigSchema:   configSchema{Type: "object", Required: []string{}},
		Capabilities:   caps,
	}
}
