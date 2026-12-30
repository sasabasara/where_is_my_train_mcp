package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"whereismytrain/internal/env"
)

// requestEvent is the "wide event": one JSON line per HTTP request. It holds
// operational fields only. Whatever a client can choose freely (arguments,
// request ids, session ids, unknown names and paths) is left out or logged as
// "other".
type requestEvent struct {
	RequestID string `json:"requestId"`
	Timestamp string `json:"timestamp"`

	Method    string          `json:"method"`
	Path      string          `json:"path"`
	MCPMethod json.RawMessage `json:"mcpMethod"`
	ToolName  json.RawMessage `json:"toolName"`

	ClientType string `json:"clientType"`

	StatusCode   int             `json:"statusCode"`
	Success      bool            `json:"success"`
	ErrorCode    json.RawMessage `json:"errorCode"`
	ErrorMessage *string         `json:"errorMessage"`

	DurationMs int64 `json:"durationMs"`

	// There are no sessions any more (the server is stateless); the key stays
	// for queries that select it, always 0.
	ActiveSessions int `json:"activeSessions"`
}

var jsonNull = json.RawMessage("null")

// otherValue is logged for a value that is not one the server knows.
const otherValue = "other"

var (
	jsonOther = json.RawMessage(`"` + otherValue + `"`)

	httpMethods = nameSet("GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE")

	mcpMethods = nameSet("initialize", "ping", "server/discover", "subscriptions/listen",
		"tools/list", "tools/call", "prompts/list", "prompts/get",
		"resources/list", "resources/read", "resources/templates/list", "resources/subscribe", "resources/unsubscribe",
		"completion/complete", "logging/setLevel",
		"notifications/initialized", "notifications/cancelled", "notifications/progress", "notifications/roots/list_changed")

	// calledNames are the names params.name can have: tools and prompts.
	calledNames = func() map[string]bool {
		names := map[string]bool{}
		for _, def := range protocol.Tools {
			names[def.Name] = true
		}
		for _, def := range protocol.Prompts {
			names[def.Name] = true
		}
		return names
	}()
)

func nameSet(names ...string) map[string]bool {
	set := map[string]bool{}
	for _, name := range names {
		set[name] = true
	}
	return set
}

// knownName is s when it is in the set, and "other" otherwise.
func knownName(set map[string]bool, s string) string {
	if set[s] {
		return s
	}
	return otherValue
}

// knownJSON is knownName for a JSON value of any type.
func knownJSON(set map[string]bool, v any) json.RawMessage {
	if s, ok := v.(string); ok && set[s] {
		return valJSON(s)
	}
	return jsonOther
}

// loggedPath is the route a request is for, not the path as it was sent.
func loggedPath(r *http.Request) string {
	switch path := requestPath(r); {
	case path == "/", path == "/mcp", path == "/.well-known/mcp/server-card.json":
		return path
	case strings.HasPrefix(path, "/mcp/"):
		return "/mcp/*"
	}
	return otherValue
}

// panicError is a panic in a tool, by the place in the code where it happened.
type panicError struct{ site string }

func (e panicError) Error() string { return "panic at " + e.site }

// panicSite names the file and line that panicked. The panic value is not
// logged: it can hold input. Call it from the deferred function that recovers.
func panicSite() string {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
	for panicking := false; ; {
		frame, more := frames.Next()
		if panicking && !strings.HasPrefix(frame.Function, "runtime.") {
			return codeSite(frame)
		}
		panicking = panicking || frame.Function == "runtime.gopanic"
		if !more {
			return "unknown"
		}
	}
}

// codeSite is "file.go:12", without the directory.
func codeSite(frame runtime.Frame) string {
	if frame.File == "" {
		return "unknown"
	}
	return filepath.Base(frame.File) + ":" + strconv.Itoa(frame.Line)
}

// errorKind describes a tool's error without its text.
func errorKind(err error) string {
	var p panicError
	switch {
	case errors.As(err, &p):
		return p.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	return "internal error"
}

// requestBody is what the server needs from a parsed JSON-RPC request body.
type requestBody struct {
	mcpMethod, toolName json.RawMessage // for the log

	// For the "method not found" answer (see sdkWriter.finish): set when the
	// body is one JSON-RPC message with a string method.
	method string
	hasID  bool
	id     json.RawMessage
}

func emptyRequestBody() requestBody {
	return requestBody{mcpMethod: jsonNull, toolName: jsonNull}
}

// describeRequestBody reads method, id and params.name from a parsed body. The
// id is for the answer only. A method or name that is missing, null or empty is
// logged as null, and one the server does not know as "other".
func describeRequestBody(body any) requestBody {
	rb := emptyRequestBody()
	if method := valGet(body, "method"); valTruthy(method) {
		rb.mcpMethod = knownJSON(mcpMethods, method)
		if s, ok := method.(string); ok {
			rb.method = s
		}
	}
	if id := valGet(body, "id"); !valNullish(id) {
		rb.hasID = true
		rb.id = valJSON(id)
	}
	if name := valGet(valGet(body, "params"), "name"); valTruthy(name) {
		rb.toolName = knownJSON(calledNames, name)
	}
	return rb
}

// detectClientType classifies the User-Agent.
func detectClientType(userAgent string) string {
	switch {
	case userAgent == "":
		return "unknown"
	case strings.Contains(userAgent, "curl"):
		return "curl"
	case strings.Contains(userAgent, "Claude") || strings.Contains(userAgent, "claude"):
		return "claude-desktop"
	case strings.Contains(userAgent, "node") || strings.Contains(userAgent, "undici"):
		return "mcp-client"
	case strings.Contains(userAgent, "Mozilla"):
		return "browser"
	}
	return "unknown"
}

// maxCapturedBody is how much of a response is kept to read its outcome.
const maxCapturedBody = 128 * 1024

// responseRecorder notes the status and keeps the response body (up to
// maxCapturedBody) so the request log can tell a failed JSON-RPC request or
// tool call from a successful one: both are HTTP 200.
type responseRecorder struct {
	http.ResponseWriter
	status int
	size   int
	body   []byte
}

func (r *responseRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	r.size += len(p)
	if r.size <= maxCapturedBody {
		r.body = append(r.body, p...)
	} else {
		r.body = nil
	}
	return r.ResponseWriter.Write(p)
}

// Flush lets a streamed response (server-sent events) through.
func (r *responseRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// outcome tells from the recorded body whether the request failed, and how.
// Messages are generic on purpose: results can contain user input.
func (r *responseRecorder) outcome() (isError bool, errorCode json.RawMessage, errorMessage *string) {
	errorCode = jsonNull
	body, err := parseJSON(r.body)
	if err != nil {
		return false, errorCode, nil // empty, a stream, or too large to keep
	}
	rpcError := valGet(body, "error")
	toolFailed := valGet(valGet(body, "result"), "isError") == true
	if code := valGet(rpcError, "code"); !valNullish(code) {
		errorCode = valJSON(code)
	}
	switch {
	case valTruthy(rpcError):
		msg := "JSON-RPC request failed"
		return true, errorCode, &msg
	case toolFailed:
		msg := "Tool returned an error"
		return true, errorCode, &msg
	}
	return false, errorCode, nil
}

// newRequestID is the first 8 hex characters of a random UUID.
func newRequestID() string {
	var b [4]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// sdkLogHandler notes the MCP SDK's warnings and errors in the error log, one
// line each: "[MCP] sdk: ERROR server.go:12 method=ping". The text and the other
// attributes are left out, because they can quote the request; the place in the
// SDK's code tells which message it was. The SDK's routine records (a stateless
// server opens a session per request, logged at info level) are dropped.
type sdkLogHandler struct {
	log *env.Logger
}

func newSDKLogger(log *env.Logger) *slog.Logger {
	return slog.New(sdkLogHandler{log: log})
}

func (h sdkLogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn
}

func (h sdkLogHandler) Handle(_ context.Context, record slog.Record) error {
	frame, _ := runtime.CallersFrames([]uintptr{record.PC}).Next()
	line := "[MCP] sdk: " + record.Level.String() + " " + codeSite(frame)
	record.Attrs(func(a slog.Attr) bool {
		if a.Key == "method" {
			line += " method=" + knownName(mcpMethods, a.Value.Resolve().String())
		}
		return true
	})
	h.log.ErrLine(line)
	return nil
}

// WithAttrs and WithGroup keep the handler as it is: only "method" is logged,
// and the SDK gives it with the record.
func (h sdkLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h sdkLogHandler) WithGroup(string) slog.Handler      { return h }

// httpErrorLog takes what net/http itself logs. That can hold a client address
// or a panic value, so only failures to accept connections are passed on.
type httpErrorLog struct{ log *env.Logger }

func (w httpErrorLog) Write(p []byte) (int, error) {
	line := "[HTTP] server warning"
	if strings.HasPrefix(string(p), "http: Accept error") {
		line = "[HTTP] " + strings.TrimSpace(string(p))
	}
	w.log.ErrLine(line)
	return len(p), nil
}
