// Package server is the MCP protocol and HTTP layer of the NYC subway server.
//
// It serves MCP over stateless Streamable HTTP (POST /mcp, one JSON response
// per request, no sessions) with the official Go SDK. The tools, prompts and
// resources that a client and the model see are served from protocol.json,
// which was recorded from the previous TypeScript implementation of this server
// (version 1.x), like testdata/protocol-exchanges and testdata/logging.json.
// The recording scripts are no longer in the repository; they and that
// implementation are in git history at commit c9a6b19. The tool logic itself
// lives behind tools.Caller.
//
// How the log lines write JSON values (jsonvalue.go) follows JavaScript's rules,
// because the recorded lines came from that implementation.
package server

import (
	"context"
	"errors"
	stdlog "log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"whereismytrain/internal/compat"
	"whereismytrain/internal/env"
	"whereismytrain/internal/tools"
)

const (
	// ServerName is the MCP server name clients see.
	ServerName = "where-is-my-train-mta"
	// Version is the server version.
	Version = "2.1.4"

	defaultPort = "3000"
)

// Deps is what the server needs from the rest of the program.
type Deps struct {
	// Env provides the clock and the log.
	Env *env.Env
	// Tools runs the MCP tools.
	Tools tools.Caller

	// Resource bodies, as JSON text.
	LinesJSON         func(ctx context.Context) (string, error) // subway://lines
	MajorStationsJSON func(ctx context.Context) (string, error) // subway://major-stations

	// Startup hooks, run by Run once the server is listening. Each may be nil.
	StartPolling    func(ctx context.Context)       // background feed poller
	LoadStationInfo func(ctx context.Context) error // station list; not waited for
	LoadGTFS        func(ctx context.Context) error // static GTFS; logged as gtfs_loaded
}

// NewHandler returns the whole HTTP application.
func NewHandler(d Deps) http.Handler { return newApp(d) }

// listenPort is the PORT environment variable, or 3000.
func listenPort() string {
	if port := os.Getenv("PORT"); port != "" {
		return port
	}
	return defaultPort
}

// Run listens on PORT (default 3000), starts the background work and serves
// until ctx is done or the process receives SIGTERM or SIGINT (Railway sends
// SIGTERM on every redeploy). Requests in flight get a few seconds to finish.
func Run(ctx context.Context, d Deps) error {
	ln, err := net.Listen("tcp", ":"+listenPort())
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return serve(ctx, d, ln)
}

// shutdownGrace is how long requests in flight may take after a stop signal.
const shutdownGrace = 10 * time.Second

// newHTTPServer sets timeouts, which net/http leaves off by default: a client
// that sends its request slowly, or does not read the answer, or keeps an idle
// connection open, is cut off.
func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func serve(ctx context.Context, d Deps, ln net.Listener) error {
	a := newApp(d)
	log, now := a.d.Env.Log, a.d.Env.Now
	srv := newHTTPServer(a)
	srv.ErrorLog = stdlog.New(httpErrorLog{log}, "", 0)

	// PORT is logged as it was given: a string from the environment, the
	// number 3000 by default.
	var port any = 3000
	if p := os.Getenv("PORT"); p != "" {
		port = p
	}
	log.Event(struct {
		Event     string `json:"event"`
		Timestamp string `json:"timestamp"`
		Port      any    `json:"port"`
		Version   string `json:"version"`
		Go        string `json:"go"`
	}{"server_start", compat.ISOString(now()), port, Version, runtime.Version()})

	// Background work stops when the server does.
	work, stopWork := context.WithCancel(ctx)
	defer stopWork()
	if d.StartPolling != nil {
		go d.StartPolling(work)
	}
	if d.LoadStationInfo != nil {
		go func() {
			// Not waited for and not fatal: the tools work without the station
			// list.
			if err := d.LoadStationInfo(work); err != nil {
				log.Event(loadEvent("station_info_loaded", now(), err))
			}
		}()
	}
	if d.LoadGTFS != nil {
		go func() {
			err := d.LoadGTFS(work)
			log.Event(loadEvent("gtfs_loaded", now(), err))
		}()
	}

	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}

	shutdown, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	err := srv.Shutdown(shutdown)
	log.Event(struct {
		Event     string `json:"event"`
		Timestamp string `json:"timestamp"`
	}{"server_stop", compat.ISOString(now())})
	if errors.Is(err, context.DeadlineExceeded) {
		// Something was still running after the grace period; drop it.
		return srv.Close()
	}
	return err
}

// loadEvent is {event, timestamp, success: true}, or with success: false and
// the error text.
func loadEvent(name string, at time.Time, err error) any {
	type loaded struct {
		Event     string `json:"event"`
		Timestamp string `json:"timestamp"`
		Success   bool   `json:"success"`
	}
	if err == nil {
		return loaded{name, compat.ISOString(at), true}
	}
	return struct {
		loaded
		Error string `json:"error"`
	}{loaded{name, compat.ISOString(at), false}, err.Error()}
}
