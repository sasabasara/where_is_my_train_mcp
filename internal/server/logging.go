package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"whereismytrain/internal/env"
	"whereismytrain/internal/jsx"
)

// requestEvent is the "wide event": one JSON line per HTTP request, with the
// same fields in the same order as the TypeScript server wrote, so existing
// log queries keep working.
type requestEvent struct {
	RequestID string `json:"requestId"`
	Timestamp string `json:"timestamp"`

	Method    string          `json:"method"`
	Path      string          `json:"path"`
	MCPMethod json.RawMessage `json:"mcpMethod"`
	MCPID     json.RawMessage `json:"mcpId"`
	ToolName  json.RawMessage `json:"toolName"`
	ToolArgs  json.RawMessage `json:"toolArgs"`

	SessionID  *string `json:"sessionId"`
	ClientType string  `json:"clientType"`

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

// requestBody is what the log needs from a parsed JSON-RPC request body, read
// as the TypeScript logger read req.body.
type requestBody struct {
	mcpMethod, mcpID, toolName, toolArgs json.RawMessage

	// For the "method not found" answer (see finishSDKResponse): set when the
	// body is one JSON-RPC message with a string method.
	method string
	hasID  bool
	id     json.RawMessage
}

func emptyRequestBody() requestBody {
	return requestBody{mcpMethod: jsonNull, mcpID: jsonNull, toolName: jsonNull, toolArgs: jsonNull}
}

// describeRequestBody reads the logged fields from a parsed body:
//
//	mcpMethod: body?.method || null
//	mcpId:     body?.id ?? null
//	toolName:  body?.params?.name || null
//	toolArgs:  redactToolArgs(body?.params?.name, body?.params?.arguments)
func describeRequestBody(body any) requestBody {
	rb := emptyRequestBody()
	if method := jsGet(body, "method"); jsTruthy(method) {
		rb.mcpMethod = jsStringify(method)
		if s, ok := method.(string); ok {
			rb.method = s
		}
	}
	if id := jsGet(body, "id"); !jsNullish(id) {
		rb.mcpID = jsStringify(id)
		rb.hasID = true
		rb.id = rb.mcpID
	}
	params := jsGet(body, "params")
	name := jsGet(params, "name")
	if jsTruthy(name) {
		rb.toolName = jsStringify(name)
	}
	if safe := redactToolArgs(name, jsGet(params, "arguments")); safe != nil {
		rb.toolArgs = jsStringify(safe)
	}
	return rb
}

// detectClientType classifies the User-Agent, as the TypeScript server did.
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

// outcome reads the recorded body as the TypeScript captureResponseOutcome did.
// Messages are generic on purpose: results can contain user input.
func (r *responseRecorder) outcome() (isError bool, errorCode json.RawMessage, errorMessage *string) {
	errorCode = jsonNull
	body, err := parseJS(r.body)
	if err != nil {
		return false, errorCode, nil // empty, a stream, or too large to keep
	}
	rpcError := jsGet(body, "error")
	toolFailed := jsGet(jsGet(body, "result"), "isError") == true
	if code := jsGet(rpcError, "code"); !jsNullish(code) {
		errorCode = jsStringify(code)
	}
	switch {
	case jsTruthy(rpcError):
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

// sessionIDPrefix is the first 8 characters of the Mcp-Session-Id a client
// sent (one it got from the TypeScript server), or nil. The Go server ignores
// the header; it is logged to see how many such clients remain.
func sessionIDPrefix(h http.Header) *string {
	values := h.Values("Mcp-Session-Id")
	if len(values) == 0 {
		return nil
	}
	prefix := jsx.Slice(strings.Join(values, ", "), 0, 8)
	if prefix == "" {
		return nil
	}
	return &prefix
}

// headerOrNil is a header's value for a log event, or nil when it was not sent.
func headerOrNil(h http.Header, name string) *string {
	values := h.Values(name)
	if len(values) == 0 {
		return nil
	}
	v := truncate(strings.Join(values, ", "), 200)
	return &v
}

// maxSDKLogLine bounds one line of the SDK's own log.
const maxSDKLogLine = 500

// sdkLogHandler passes the MCP SDK's warnings and errors on to the error log,
// one line each: "[MCP] sdk: <message> key=value ...". The SDK's routine
// records (a stateless server opens a session per request, logged at info
// level) are dropped.
type sdkLogHandler struct {
	log   *env.Logger
	attrs []slog.Attr
}

func newSDKLogger(log *env.Logger) *slog.Logger {
	return slog.New(sdkLogHandler{log: log})
}

func (h sdkLogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn
}

func (h sdkLogHandler) Handle(_ context.Context, record slog.Record) error {
	var line strings.Builder
	line.WriteString("[MCP] sdk: ")
	line.WriteString(record.Message)
	add := func(a slog.Attr) bool {
		line.WriteString(" " + a.Key + "=" + a.Value.Resolve().String())
		return true
	}
	for _, a := range h.attrs {
		add(a)
	}
	record.Attrs(add)
	// One line, whatever the message holds, and not a long one.
	h.log.ErrLine(truncate(strings.Join(strings.Fields(line.String()), " "), maxSDKLogLine))
	return nil
}

func (h sdkLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.attrs = append(h.attrs[:len(h.attrs):len(h.attrs)], attrs...)
	return h
}

// WithGroup keeps the handler as it is: the lines are flat.
func (h sdkLogHandler) WithGroup(string) slog.Handler { return h }
