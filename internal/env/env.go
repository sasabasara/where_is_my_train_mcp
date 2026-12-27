// Package env carries the few things every service needs from the outside
// world: the clock, the HTTP client, the cache directory and the log sink.
// Production uses Default(); tests swap in a frozen clock and a fake transport.
package env

import (
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"whereismytrain/internal/jsx"
)

// Env is shared by all services of one server instance. Fields are set once,
// before the services start, and never changed afterwards.
type Env struct {
	// Now is the wall clock. Everything that the TypeScript server read with
	// Date.now() or new Date() goes through this.
	Now func() time.Time
	// HTTP performs every upstream request (MTA feeds, data.ny.gov, GTFS zip).
	// Per-request timeouts are set by the callers with context deadlines.
	HTTP *http.Client
	// CacheDir is the root of the on-disk caches ("cache/gtfs_regular",
	// "cache/stations"), relative to the working directory by default.
	CacheDir string
	// Log writes structured events and plain lines.
	Log *Logger
}

// Default is the production environment.
func Default() *Env {
	return &Env{
		Now:      time.Now,
		HTTP:     &http.Client{},
		CacheDir: "cache",
		Log:      NewLogger(os.Stdout, os.Stderr),
	}
}

// NowMs is Date.now(): Unix time in milliseconds.
func (e *Env) NowMs() int64 { return e.Now().UnixMilli() }

// Logger writes one line per call. Out is where console.log went, Err where
// console.error went. Safe for concurrent use.
type Logger struct {
	mu  sync.Mutex
	out io.Writer
	err io.Writer
}

func NewLogger(out, err io.Writer) *Logger { return &Logger{out: out, err: err} }

// Discard drops everything; handy in tests.
func Discard() *Logger { return NewLogger(io.Discard, io.Discard) }

// Event writes v as one compact JSON line to Out (console.log(JSON.stringify(v))).
// Use a struct or *jsx.Object so the field order is fixed.
func (l *Logger) Event(v any) { l.write(l.out, v) }

// ErrEvent writes v as one compact JSON line to Err.
func (l *Logger) ErrEvent(v any) { l.write(l.err, v) }

// Line writes a plain text line to Out.
func (l *Logger) Line(s string) { l.writeLine(l.out, s) }

// ErrLine writes a plain text line to Err.
func (l *Logger) ErrLine(s string) { l.writeLine(l.err, s) }

func (l *Logger) write(w io.Writer, v any) {
	b, err := jsx.Marshal(v)
	if err != nil {
		l.writeLine(l.err, "log marshal failed: "+err.Error())
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	w.Write(append(b, '\n'))
}

func (l *Logger) writeLine(w io.Writer, s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	io.WriteString(w, s+"\n")
}
