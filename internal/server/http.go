package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"whereismytrain/internal/compat"
	"whereismytrain/internal/env"
)

// maxRequestBody is the largest request body accepted on /mcp: 100 KB.
const maxRequestBody = 102400

// app is the whole HTTP application: CORS, the request log, the health and
// server-card pages, and the /mcp endpoint (rate limit, body checks, then the
// MCP SDK's stateless Streamable HTTP handler).
type app struct {
	d       Deps
	mcp     http.Handler // the SDK handler behind /mcp
	limiter *rateLimiter
	origins map[string]bool // trusted browser origins, besides the server's own
}

func newApp(d Deps) *app {
	// Fill what a caller (a test, mostly) left out, without touching its Env.
	e := env.Env{}
	if d.Env != nil {
		e = *d.Env
	}
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.Log == nil {
		e.Log = env.Discard()
	}
	d.Env = &e

	a := &app{d: d, limiter: newRateLimiter(e.Now), origins: map[string]bool{}}
	for _, entry := range strings.Split(os.Getenv("MCP_ALLOWED_ORIGINS"), ",") {
		origin := strings.TrimSpace(entry)
		u, err := url.Parse(origin)
		if err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" &&
			origin == u.Scheme+"://"+u.Host && !strings.ContainsAny(origin, "*,") {
			a.origins[origin] = true
		}
	}
	server := a.newMCPServer()
	a.mcp = mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{
			// No sessions: every POST is served on its own. A client that still
			// sends an Mcp-Session-Id from version 1.x, which had sessions, is
			// served too; the header is not read.
			Stateless: true,
			// One JSON response per request instead of an event stream.
			JSONResponse:        true,
			MaxRequestBodyBytes: maxRequestBody,
			// A 2026-07-28 client that hangs up ends its own tool call. Feed and
			// station downloads are shared between riders and go on without it.
			PropagateRequestCancellation: true,
			Logger:                       newSDKLogger(e.Log),
		},
	)
	return a
}

func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	allowed := a.setCORSHeaders(w.Header(), r)
	if r.Method == http.MethodOptions {
		// Preflight: answered for every path, and not logged.
		if !allowed {
			writeOriginRefused(w)
			return
		}
		writeBody(w, http.StatusOK, "text/plain; charset=utf-8", []byte("OK"))
		return
	}

	start := a.d.Env.Now()
	rec := &responseRecorder{ResponseWriter: w}
	body := emptyRequestBody()
	defer a.logRequest(rec, r, start, &body)
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		if p == http.ErrAbortHandler {
			panic(p)
		}
		a.d.Env.Log.ErrLine("[HTTP] panic at " + panicSite())
		if rec.status == 0 {
			writeRPCError(rec, http.StatusInternalServerError, -32603, "Internal error")
		}
	}()
	if !allowed {
		writeOriginRefused(rec)
		return
	}
	a.route(rec, r, &body)
}

func writeOriginRefused(w http.ResponseWriter) {
	writeRPCError(w, http.StatusForbidden, -32000, "Origin not allowed")
}

// setCORSHeaders sets the CORS headers and reports whether the request may go
// on. On /mcp a browser must come from this server's own origin or a trusted one;
// a client that sends no Origin is not a browser. Other paths allow any origin.
// The allowed headers repeat what the preflight asks for, so headers added by
// newer MCP versions work without listing each one (there are no cookies or
// credentials here).
func (a *app) setCORSHeaders(h http.Header, r *http.Request) bool {
	if requestPath(r) == "/mcp" {
		h.Add("Vary", "Origin")
		if values := r.Header.Values("Origin"); len(values) != 0 {
			scheme := "http://"
			if r.TLS != nil {
				scheme = "https://"
			}
			origin := values[0]
			if len(values) != 1 || (origin != scheme+r.Host && !a.origins[origin]) {
				return false
			}
			h.Set("Access-Control-Allow-Origin", origin)
		}
	} else {
		h.Set("Access-Control-Allow-Origin", "*")
	}
	h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	if requested, ok := r.Header["Access-Control-Request-Headers"]; ok {
		h.Set("Access-Control-Allow-Headers", strings.Join(requested, ", "))
	} else {
		h.Set("Access-Control-Allow-Headers", "Content-Type, mcp-session-id, mcp-protocol-version")
	}
	h.Set("Access-Control-Expose-Headers", "mcp-session-id")
	return true
}

// requestPath is the path routes are matched by: as it was sent (still
// percent-encoded), without regard to case or one trailing slash.
func requestPath(r *http.Request) string {
	path := strings.ToLower(r.URL.EscapedPath())
	if len(path) > 1 {
		path = strings.TrimSuffix(path, "/")
	}
	return path
}

func (a *app) route(w http.ResponseWriter, r *http.Request, body *requestBody) {
	path := requestPath(r)
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	switch {
	case path == "/" && read:
		writeJSON(w, http.StatusOK, healthBody())
	case path == "/.well-known/mcp/server-card.json" && read:
		writeJSON(w, http.StatusOK, serverCard())
	case path == "/mcp":
		a.serveMCP(w, r, body)
	case strings.HasPrefix(path, "/mcp/"):
		// Nothing lives here, but the rate limit covers it.
		if a.allow(w, r) {
			writeNotFound(w)
		}
	default:
		writeNotFound(w)
	}
}

func (a *app) serveMCP(w http.ResponseWriter, r *http.Request, body *requestBody) {
	if !a.allow(w, r) {
		return
	}

	if r.Method == http.MethodPost {
		raw, ok := readRequestBody(w, r)
		if !ok {
			return
		}
		// An empty body, or one that is not declared as JSON, is left to the
		// SDK to refuse.
		if len(raw) > 0 && isJSONType(r.Header.Get("Content-Type")) {
			parsed, ok := parseJSONRPCBody(raw)
			*body = describeRequestBody(parsed)
			if !ok {
				writeRPCError(w, http.StatusBadRequest, -32700, "Parse error: request body is not a valid JSON-RPC message")
				return
			}
			if isBatch(raw) {
				// One call per request: a batch would be many calls for one count
				// against the rate limit. The protocol dropped batches in 2025-06-18.
				writeRPCError(w, http.StatusBadRequest, -32600, "Invalid request: batches are not supported")
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		r.ContentLength = int64(len(raw))
	}

	sw := &sdkWriter{w: w}
	a.mcp.ServeHTTP(sw, r)
	if r.Context().Err() != nil {
		return // the client is gone: no answer, and logged as such
	}
	sw.finish(body, a.d.Env.Log)
}

// allow applies the rate limit and reports whether the request may go on. It
// sets the RateLimit headers either way and answers 429 itself.
func (a *app) allow(w http.ResponseWriter, r *http.Request) bool {
	remaining, resetSeconds, limited := a.limiter.hit(clientKey(r))
	setRateLimitHeaders(w.Header(), remaining, resetSeconds)
	if !limited {
		return true
	}
	w.Header().Set("Retry-After", strconv.Itoa(resetSeconds))
	writeRPCError(w, http.StatusTooManyRequests, -32000, "Rate limit exceeded. Try again in a minute.")
	return false
}

// readRequestBody reads a POST body, refusing compressed bodies (415) and
// bodies over maxRequestBody (413). MCP clients do not compress requests.
func readRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	for _, enc := range r.Header.Values("Content-Encoding") {
		if enc = strings.ToLower(strings.TrimSpace(enc)); enc != "" && enc != "identity" {
			writeRPCError(w, http.StatusUnsupportedMediaType, -32600, "Invalid request: unsupported content encoding")
			return nil, false
		}
	}
	tooLarge := func() ([]byte, bool) {
		// The rest of the body is not read: close the connection after the answer.
		w.Header().Set("Connection", "close")
		writeRPCError(w, http.StatusRequestEntityTooLarge, -32600, "Invalid request: request entity too large")
		return nil, false
	}
	if r.ContentLength > maxRequestBody {
		return tooLarge()
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return tooLarge()
		}
		writeRPCError(w, http.StatusBadRequest, -32600, "Invalid request: request body could not be read")
		return nil, false
	}
	return raw, true
}

func isJSONType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == "application/json"
}

// isBatch reports whether a JSON body is an array of messages.
func isBatch(raw []byte) bool {
	return bytes.HasPrefix(bytes.TrimLeft(raw, " \t\r\n"), []byte("["))
}

// parseJSONRPCBody parses a request body and reports false when it is not JSON
// or does not have the envelope of a JSON-RPC 2.0 message (or a batch of
// them). Everything else about the message is the SDK's to judge. The parsed
// value is returned whenever the body is JSON (the request log reads it),
// except when it is nested too deeply to read here.
func parseJSONRPCBody(raw []byte) (any, bool) {
	// The body must be an object or an array.
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') || !json.Valid(raw) {
		return nil, false
	}
	parsed, err := parseJSON(raw)
	if err != nil {
		return nil, true
	}
	// The envelope JSON-RPC 2.0 prescribes: the version tag, a string method
	// if there is one, and an id that is a string, a number or null.
	isMessage := func(v any) bool {
		if valGet(v, "jsonrpc") != "2.0" {
			return false
		}
		switch valGet(v, "method").(type) {
		case string, undefinedValue:
		default:
			return false
		}
		switch valGet(v, "id").(type) {
		case string, float64, nil, undefinedValue:
			return true
		}
		return false
	}
	if batch, ok := parsed.([]any); ok {
		for _, msg := range batch {
			if !isMessage(msg) {
				return parsed, false
			}
		}
		return parsed, true
	}
	return parsed, isMessage(parsed)
}

// sdkWriter holds the SDK handler's response until it is complete, so that
// finish can put it into JSON-RPC form where the SDK answers in plain text.
// A server-sent event stream is passed straight through instead.
type sdkWriter struct {
	w      http.ResponseWriter
	status int
	stream bool
	buf    bytes.Buffer
}

func (s *sdkWriter) Header() http.Header { return s.w.Header() }

func (s *sdkWriter) WriteHeader(code int) {
	if s.status != 0 {
		return
	}
	s.status = code
	if mediaType, _, _ := mime.ParseMediaType(s.w.Header().Get("Content-Type")); mediaType == "text/event-stream" {
		s.stream = true
		s.w.WriteHeader(code)
	}
}

func (s *sdkWriter) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.WriteHeader(http.StatusOK)
	}
	if s.stream {
		return s.w.Write(p)
	}
	return s.buf.Write(p)
}

func (s *sdkWriter) Flush() {
	if f, ok := s.w.(http.Flusher); ok && s.stream {
		f.Flush()
	}
}

// Limits for JSON-RPC error messages that come from the SDK, which can repeat
// what the client sent (a method name, the params it could not decode).
const (
	maxErrorMessage = 300
	maxErrorBody    = 1024
)

// finish sends the held response.
func (s *sdkWriter) finish(req *requestBody, log *env.Logger) {
	if s.stream || s.status == 0 {
		// Streamed already; or the SDK wrote nothing, which is what it does
		// when the client went away before the answer was ready.
		return
	}
	status, body := s.status, s.buf.Bytes()
	h := s.w.Header()
	switch isJSON := isJSONType(h.Get("Content-Type")); {
	case status >= 400 && !isJSON:
		// The SDK refused the request before handling it, in plain text
		// (http.Error). Clients expect JSON-RPC.
		text := strings.TrimSpace(string(body))
		switch {
		case status >= 500:
			// Something broke inside the SDK. As for any internal error, the
			// client is not told what. The text is not logged either: it can
			// quote the request.
			log.ErrLine("[MCP] HTTP " + strconv.Itoa(status))
			body = rpcErrorBody(-32603, "Internal error")
		case status == http.StatusBadRequest && req.method != "" && strings.Contains(text, fmt.Sprintf("%q unsupported", req.method)):
			// A method the SDK does not know, under a protocol version before
			// 2026-07-28 (for later versions the SDK answers in JSON itself).
			// Answer as JSON-RPC prescribes: an error for a request, nothing for
			// a notification.
			if !req.hasID {
				h.Del("Content-Type")
				h.Del("X-Content-Type-Options")
				s.w.WriteHeader(http.StatusAccepted)
				return
			}
			status = http.StatusOK
			body = compat.MustMarshal(struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Error   rpcError        `json:"error"`
			}{"2.0", req.id, rpcError{Code: -32601, Message: "Method not found"}})
		default:
			if line, _, _ := strings.Cut(text, "\n"); line != "" {
				text = line
			}
			if text == "" {
				text = http.StatusText(status)
			}
			body = rpcErrorBody(-32000, shorten(text, maxErrorMessage))
		}
		h.Set("Content-Type", "application/json")
	case isJSON && len(body) > maxErrorBody:
		body = boundRPCError(body)
	}
	if len(body) > 0 {
		h.Set("Content-Length", strconv.Itoa(len(body)))
	}
	s.w.WriteHeader(status)
	s.w.Write(body)
}

// boundRPCError shortens the message of a large JSON-RPC error response.
// Results (and anything it cannot read) are returned unchanged.
func boundRPCError(body []byte) []byte {
	var envelope struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   *struct {
			Code    json.RawMessage `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data,omitempty"`
		} `json:"error,omitempty"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Error == nil {
		return body
	}
	envelope.Error.Message = shorten(envelope.Error.Message, maxErrorMessage)
	if len(envelope.Error.Data) > maxErrorBody/2 {
		envelope.Error.Data = nil
	}
	if len(envelope.ID) == 0 {
		envelope.ID = jsonNull
	}
	out, err := compat.Marshal(envelope)
	if err != nil {
		return body
	}
	return out
}

// shorten cuts s to max bytes and marks the cut.
func shorten(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return truncate(s, max) + "…"
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// rpcErrorBody is a JSON-RPC error for a request that could not be tied to an
// id. The order of the members is that of the recorded answers.
func rpcErrorBody(code int, message string) []byte {
	return compat.MustMarshal(struct {
		JSONRPC string   `json:"jsonrpc"`
		Error   rpcError `json:"error"`
		ID      any      `json:"id"`
	}{"2.0", rpcError{code, message}, nil})
}

func writeRPCError(w http.ResponseWriter, status, code int, message string) {
	writeBody(w, status, "application/json; charset=utf-8", rpcErrorBody(code, message))
}

func writeNotFound(w http.ResponseWriter) {
	writeRPCError(w, http.StatusNotFound, -32600, "Invalid request: not found")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	writeBody(w, status, "application/json; charset=utf-8", compat.MustMarshal(v))
}

func writeBody(w http.ResponseWriter, status int, contentType string, body []byte) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	w.Write(body)
}

// statusClientClosedRequest is logged (never sent) for a request whose client
// disconnected before there was an answer; nginx's convention.
const statusClientClosedRequest = 499

// logRequest writes the request's wide event once the response is complete.
func (a *app) logRequest(rec *responseRecorder, r *http.Request, start time.Time, body *requestBody) {
	status := rec.status
	if status == 0 {
		// Nothing was written. With the client still there, net/http sends an
		// empty 200. A client that hung up before the answer gets none: logged
		// as 499.
		status = http.StatusOK
		if r.Context().Err() != nil {
			status = statusClientClosedRequest
		}
	}
	isError, errorCode, errorMessage := rec.outcome()
	now := a.d.Env.Now()
	a.d.Env.Log.Event(requestEvent{
		RequestID: newRequestID(),
		Timestamp: compat.ISOString(now),

		Method:    knownName(httpMethods, r.Method),
		Path:      loggedPath(r),
		MCPMethod: body.mcpMethod,
		ToolName:  body.toolName,

		ClientType: detectClientType(r.Header.Get("User-Agent")),

		StatusCode:   status,
		Success:      status < 400 && !isError,
		ErrorCode:    errorCode,
		ErrorMessage: errorMessage,

		DurationMs: now.UnixMilli() - start.UnixMilli(),
	})
}
