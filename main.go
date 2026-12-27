// Command whereismytrain is an MCP server with NYC subway information from the
// MTA's public data feeds, served over Streamable HTTP on PORT (default 3000).
package main

import (
	"context"
	"fmt"
	"os"
	_ "time/tzdata" // the container image has no zoneinfo files

	"whereismytrain/internal/alerts"
	"whereismytrain/internal/env"
	"whereismytrain/internal/feeds"
	"whereismytrain/internal/server"
	"whereismytrain/internal/stations"
	"whereismytrain/internal/tools"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "server error:", err)
		os.Exit(1)
	}
}

func run() error {
	e := env.Default()
	stationService := stations.New(e)
	feedService := feeds.New(e)
	defer feedService.Close()

	handlers := tools.New(tools.Deps{
		Env:      e,
		Stations: stationService,
		Feeds:    feedService,
		Alerts:   alerts.New(e, feedService, stationService),
	})

	return server.Run(context.Background(), server.Deps{
		Env:               e,
		Tools:             handlers,
		LinesJSON:         handlers.LinesJSON,
		MajorStationsJSON: handlers.MajorStationsJSON,
		StartPolling:      feedService.StartPolling,
		LoadStationInfo:   stationService.EnsureStationInfoLoaded,
		LoadGTFS:          stationService.EnsureDataLoaded,
	})
}
