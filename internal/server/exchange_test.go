package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"whereismytrain/internal/compat"
	"whereismytrain/internal/tools"
)

// Every request recorded against the reference server (testdata/protocol-exchanges) is
// replayed against the Go server. The reference server is version 1.x of this
// server (see the package comment). For each request this table says what the Go
// server answers: the same as the reference server, or something else, and then
// why. The request log is compared too.
//
// A recorded exchange without an entry fails the test, so does an entry
// without a recording.

type goAnswer struct {
	// same: status and JSON body are those of the reference server.
	same bool
	// sdkExtras: same, after undoing what the Go SDK always does to list and
	// read results (see undoSDKExtras).
	sdkExtras bool

	// Otherwise the Go answer: status and JSON body (empty: no body), or a
	// check of the response when the body is not a fixed text.
	status int
	body   string
	check  func(t *testing.T, e *exchange, resp *httpResponse)
	// why the answer differs: the decision behind it, or the SDK source that
	// makes it so.
	why string

	// event: members of the request log event that differ from the reference
	// server's, as a JSON object. Everything else must be identical.
	event string
	// toolLines: the "[Tool] ..." lines logged, when not the reference server's.
	toolLines []string
	// elsewhere names the test that covers the exchange instead.
	elsewhere string
}

func rpcErrorJSON(code int, message string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","error":{"code":%d,"message":%q},"id":null}`, code, message)
}

func rpcErrorFor(id string, code int, message string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":%q}}`, id, code, message)
}

func toolErrorJSON(id, text string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":%q}],"isError":true}}`, id, text)
}

// failed is the event of a request refused with a JSON-RPC error body.
func failed(status, code int) string {
	return fmt.Sprintf(`{"statusCode":%d,"success":false,"errorCode":%d,"errorMessage":"JSON-RPC request failed"}`, status, code)
}

const (
	succeeded = `{"statusCode":200,"success":true,"errorCode":null,"errorMessage":null}`

	stateless    = "decision 1: stateless transport, the Mcp-Session-Id header is not read (SDK streamable.go:150-157), so a request needs no session"
	notAllowed   = "decision 1: a stateless server only takes POST (SDK streamable.go:417-423 answers 405 with Allow: POST); clients read 405 as \"no event stream\" (GET) and \"cannot end sessions\" (DELETE)"
	sdkAccept    = "SDK streamable.go:430-435: 400, not 406, when Accept lacks one of the two types; */* counts as both"
	sdkWording   = "same kind of answer and same code; the wording is the Go SDK's"
	jsonNotFound = "decision 5: errors are JSON-RPC shaped; Express answered with an HTML page"
	// A 404 is a JSON-RPC error now; and request bodies are only read on /mcp.
	notFoundEvent  = `{"errorCode":-32600,"errorMessage":"JSON-RPC request failed"}`
	bodyNotParsed  = `{"mcpMethod":null,"errorCode":-32600,"errorMessage":"JSON-RPC request failed"}`
	noEcho         = "decision 3: the answer does not repeat the offending value"
	requestShape   = "the request itself is malformed: a JSON-RPC error as from the reference server, with code -32602 (invalid params) where that said -32603 with a dump of the validation error"
	methodNotAllow = "Method Not Allowed"
)

var notAllowedAnswer = goAnswer{status: 405, body: rpcErrorJSON(-32000, methodNotAllow), why: notAllowed}

func (a goAnswer) withEvent(event string) goAnswer { a.event = event; return a }

var answers = map[string]goAnswer{
	// ---- lifecycle ----
	"initialize-2024-11-05":    initializeAnswer,
	"initialize-2025-03-26":    initializeAnswer,
	"initialize-2025-06-18":    initializeAnswer,
	"initialize-2025-11-25":    initializeAnswer,
	"initialize-2026-07-28":    initializeAnswer, // both answer 2025-11-25: initialize cannot negotiate 2026-07-28
	"initialize-1999-01-01":    initializeAnswer, // both answer 2025-11-25
	"notification-initialized": {same: true},
	"ping":                     {same: true},
	"request-id-string":        {same: true},
	"request-id-zero":          {same: true},
	"unknown-method":           {same: true},
	"unknown-notification":     {same: true},
	"batch-ping": {status: 400, body: rpcErrorJSON(-32600, "Invalid request: batches are not supported"),
		why:   "a batch would be many calls for one count against the rate limit, and batching left the protocol in 2025-06-18; the reference server still answered batches",
		event: failed(400, -32600)},
	"not-jsonrpc-object": {status: 400, body: rpcErrorJSON(-32700, "Parse error: request body is not a valid JSON-RPC message"),
		why: "same status and code; one message for a body that is not JSON and one that is not JSON-RPC"},
	"logging-set-level": {status: 200, body: `{"jsonrpc":"2.0","id":2,"result":{}}`,
		why:   "SDK server.go:2438-2444 implements logging/setLevel for every server, also without the logging capability; harmless (nothing is logged to clients)",
		event: succeeded},
	"completion-complete": {status: 200, body: rpcErrorFor("2", -32601, `method not found: "completion/complete"`), why: sdkWording},
	"resources-subscribe": {status: 200, body: rpcErrorFor("2", -32601, `method not found: "resources/subscribe"`), why: sdkWording},

	// ---- lists ----
	"tools-list":                    {sdkExtras: true},
	"tools-list-no-protocol-header": {sdkExtras: true},
	"tools-list-cursor": {status: 200, body: rpcErrorFor("2", -32602, "invalid params"),
		why:   "SDK server.go:2535-2540: a cursor the server did not issue is invalid params, as the spec says; the reference server ignored the cursor",
		event: failed(200, -32602)},
	"prompts-list":             {sdkExtras: true},
	"resources-list":           {sdkExtras: true},
	"resources-templates-list": {sdkExtras: true},

	// ---- tools/call: the handler runs ----
	"call-find-station":              {same: true},
	"call-find-station-tool-error":   {same: true},
	"call-nearest-station":           {same: true},
	"call-station-transfers-stop-id": {same: true},
	"call-next-trains":               {same: true},
	"call-next-trains-ambiguous":     {same: true},
	"call-subway-alerts":             {same: true},
	"call-service-disruptions":       {same: true},
	"call-elevator-status":           {same: true},
	"call-no-arguments-all-optional": {same: true},
	"call-extra-key":                 {same: true},
	"call-at-max-length":             {same: true},

	// ---- tools/call: refused ----
	"call-unknown-tool":         {same: true},
	"call-wrong-type":           {same: true},
	"call-missing-required":     {same: true},
	"call-no-arguments":         {same: true},
	"call-over-max":             {same: true},
	"call-under-min":            {same: true},
	"call-over-max-length":      {same: true},
	"call-huge-over-max-length": {same: true},
	"call-enum-wrong-type":      {same: true},
	"call-wrong-boolean":        {same: true},
	"call-wrong-array":          {same: true},
	"call-wrong-array-item":     {same: true},
	"call-null-optional":        {same: true},
	"call-number-as-string":     {same: true},
	"call-two-errors":           {same: true},
	"call-bad-enum": {status: 200, why: noEcho,
		body: toolErrorJSON("2", "MCP error -32602: Input validation error: Invalid arguments for tool subway_alerts: Invalid enum value. Expected 'ALL' | 'CRITICAL' | 'MAJOR' | 'MINOR' | 'PLANNED' at severity")},
	"call-huge-bad-enum": {status: 200, why: noEcho + " (reference server: 90 KB)",
		body: toolErrorJSON("2", "MCP error -32602: Input validation error: Invalid arguments for tool subway_alerts: Invalid enum value. Expected 'ALL' | 'CRITICAL' | 'MAJOR' | 'MINOR' | 'PLANNED' at severity")},
	"call-huge-bad-array": {status: 200, why: "decision 3: a bounded answer, the first 5 problems and a count (reference server: 2.6 MB, one line per element)",
		body: toolErrorJSON("2", "MCP error -32602: Input validation error: Invalid arguments for tool nearest_station: "+
			"Expected string, received number at service_filter[0]\nExpected string, received number at service_filter[1]\nExpected string, received number at service_filter[2]\n"+
			"Expected string, received number at service_filter[3]\nExpected string, received number at service_filter[4]\n(and 44996 more)")},
	"call-null-arguments":   {status: 200, body: rpcErrorFor("2", -32602, "Invalid params: arguments must be an object"), why: requestShape, event: failed(200, -32602)},
	"call-array-arguments":  {status: 200, body: rpcErrorFor("2", -32602, "Invalid params: arguments must be an object"), why: requestShape, event: failed(200, -32602)},
	"call-string-arguments": {status: 200, body: rpcErrorFor("2", -32602, "Invalid params: arguments must be an object"), why: requestShape, event: failed(200, -32602)},
	"call-no-name":          {status: 200, body: rpcErrorFor("2", -32602, "Invalid params: missing tool name"), why: requestShape, event: failed(200, -32602)},
	"call-no-params": {status: 400, body: rpcErrorJSON(-32000, `invalid request: missing required "params"`),
		why:   "SDK streamable.go:1645-1654 refuses a request without required params before handling it, with HTTP 400 (reference server: HTTP 200 with a JSON-RPC error -32603)",
		event: failed(400, -32000)},

	// ---- prompts ----
	"prompt-train-arrivals":                 {same: true},
	"prompt-service-alerts-line":            {same: true},
	"prompt-service-alerts-no-argument":     {same: true},
	"prompt-service-alerts-empty-arguments": {same: true},
	"prompt-service-alerts-empty-line":      {same: true},
	"prompt-elevator-status":                {same: true},
	"prompt-extra-argument":                 {same: true},
	"prompt-train-arrivals-missing-argument": {status: 200, why: sdkWording,
		body: rpcErrorFor("2", -32602, `invalid params: missing required argument "station" for prompt "check_train_arrivals"`)},
	"prompt-elevator-status-missing-argument": {status: 200, why: sdkWording,
		body: rpcErrorFor("2", -32602, `invalid params: missing required argument "station" for prompt "check_elevator_status"`)},
	"prompt-unknown": {status: 200, body: rpcErrorFor("2", -32602, `unknown prompt "no_such_prompt"`), why: sdkWording},
	"prompt-wrong-argument-type": {status: 200, why: requestShape + "; the message is the Go SDK's (shared.go:362)",
		event: failed(200, -32602),
		check: func(t *testing.T, _ *exchange, resp *httpResponse) {
			body := resp.JSON(t)
			message, _ := at(t, body, "error", "message").(string)
			if code := at(t, body, "error", "code"); code != float64(-32602) || !strings.HasPrefix(message, "handling 'prompts/get': invalid params") {
				t.Errorf("want JSON-RPC error -32602 about invalid params, got %s", resp.Body)
			}
		}},

	// ---- resources ----
	"resource-lines":          {sdkExtras: true},
	"resource-major-stations": {sdkExtras: true},
	"resource-unknown": {status: 200, body: `{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"Resource not found","data":{"uri":"subway://nope"}}}`,
		why: "same kind and code; SDK resource.go:45-53 words it per SEP-2164, with the URI as data"},
	"resource-no-uri": {status: 200, body: `{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"Resource not found","data":{"uri":""}}}`,
		why: requestShape, event: failed(200, -32602)},

	// ---- plain HTTP ----
	"http-root":       versionAnswer,
	"http-root-query": versionAnswer,
	"http-head-root":  {same: true},
	"http-server-card": {status: 200, why: "decision 5: the two descriptions no longer say \"real-time\"/\"live\"; version 2.1.3",
		check: func(t *testing.T, e *exchange, resp *httpResponse) {
			want := e.responseJSON(t).(map[string]any)
			want["description"] = "NYC Subway MCP server providing train arrivals, service alerts, and station information from MTA data feeds (may not be real time)."
			want["version"] = Version
			nextTrains := at(t, want, "capabilities", "tools", 1).(map[string]any)
			if nextTrains["name"] != "next_trains" {
				t.Fatalf("second tool of the card is %v", nextTrains["name"])
			}
			nextTrains["description"] = "Predicted train arrivals at a station from MTA feeds (may not be real time): line, direction, destination, and predicted arrival time"
			if d := diffJSON("", want, resp.JSON(t)); d != nil {
				t.Errorf("server card differs from the reference server's beyond the intended changes:\n%s", strings.Join(d, "\n"))
			}
		}},
	"http-unknown-path":               {status: 404, body: rpcErrorJSON(-32600, "Invalid request: not found"), why: jsonNotFound, event: notFoundEvent},
	"http-post-unknown-path":          {status: 404, body: rpcErrorJSON(-32600, "Invalid request: not found"), why: jsonNotFound + "; request bodies are only read on /mcp", event: bodyNotParsed},
	"http-post-root":                  {status: 404, body: rpcErrorJSON(-32600, "Invalid request: not found"), why: jsonNotFound + "; request bodies are only read on /mcp", event: bodyNotParsed},
	"http-mcp-subpath":                {status: 404, body: rpcErrorJSON(-32600, "Invalid request: not found"), why: jsonNotFound + "; request bodies are only read on /mcp", event: bodyNotParsed},
	"http-options-preflight":          {same: true},
	"http-options-no-request-headers": {same: true},
	"http-options-unknown-path":       {same: true},
	"http-mcp-trailing-slash":         {same: true},
	"http-mcp-uppercase":              {same: true},
	"http-mcp-query":                  {same: true},
	"http-content-type-charset":       {same: true},
	"http-identity-content-encoding":  {same: true},
	"http-body-at-limit":              {same: true},
	"http-body-over-limit-by-one":     {same: true},
	"http-oversized-body":             {same: true},
	"http-invalid-json":               {same: true},
	"http-json-scalar-body":           {same: true},
	"http-get-mcp-no-session":         notAllowedAnswer.withEvent(failed(405, -32000)),
	"http-get-mcp-unknown-session":    notAllowedAnswer.withEvent(failed(405, -32000)),
	"http-delete-mcp-no-session":      notAllowedAnswer.withEvent(failed(405, -32000)),
	"http-delete-mcp-unknown-session": notAllowedAnswer.withEvent(failed(405, -32000)),
	"http-delete-session":             notAllowedAnswer.withEvent(failed(405, -32000)),
	"http-put-mcp":                    {status: 405, body: rpcErrorJSON(-32000, methodNotAllow), why: "SDK streamable.go:417-423: /mcp exists, the method does not (Express: 404 HTML page); the body is not read", event: `{"mcpMethod":null,"statusCode":405,"errorCode":-32000,"errorMessage":"JSON-RPC request failed"}`},
	"http-post-unknown-session":       {sdkExtras: true, why: stateless, event: succeeded},
	"http-post-inherited-key-session": {sdkExtras: true, why: stateless, event: succeeded},
	"http-post-deleted-session":       {sdkExtras: true, why: stateless, event: succeeded},
	"http-post-no-session-tools-list": {sdkExtras: true, why: stateless, event: succeeded},
	"http-post-no-session-ping":       {status: 200, body: `{"jsonrpc":"2.0","id":2,"result":{}}`, why: stateless, event: succeeded},
	"http-post-no-session-tools-call": {status: 200, why: stateless, event: succeeded,
		body:      fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":%q}],"structuredContent":%s}}`, okText, okText),
		toolLines: []string{`[Tool] find_station called`, `[Tool] find_station completed: 3 trip(s), 1 alert(s)`}},
	"http-empty-body": {status: 400, body: rpcErrorJSON(-32000, "POST requires a non-empty body"),
		why: "same status and code; SDK streamable.go:1594-1597 (reference server: the session error, having read an empty body as {})"},
	"http-gzip-body": {status: 415, body: rpcErrorJSON(-32600, "Invalid request: unsupported content encoding"),
		why:   "decision 5: compressed request bodies are refused (the reference server inflated them)",
		event: `{"mcpMethod":null,"statusCode":415,"success":false,"errorCode":-32600,"errorMessage":"JSON-RPC request failed"}`},
	"http-unknown-content-encoding": {status: 415, body: rpcErrorJSON(-32600, "Invalid request: unsupported content encoding"),
		why: "same status and code; the encoding's name is not repeated"},
	"http-wrong-content-type": {status: 415, body: rpcErrorJSON(-32000, "Content-Type must be 'application/json'"), why: sdkWording},
	"http-no-accept":          {status: 400, body: rpcErrorJSON(-32000, "Accept must contain both 'application/json' and 'text/event-stream'"), why: sdkAccept, event: `{"statusCode":400}`},
	"http-accept-json-only":   {status: 400, body: rpcErrorJSON(-32000, "Accept must contain both 'application/json' and 'text/event-stream'"), why: sdkAccept, event: `{"statusCode":400}`},
	"http-accept-any":         {status: 200, body: `{"jsonrpc":"2.0","id":2,"result":{}}`, why: sdkAccept, event: succeeded},
	"http-bad-protocol-version-header": {status: 400, why: sdkWording,
		body: rpcErrorJSON(-32000, "Bad Request: Unsupported protocol version (supported versions: 2026-07-28,2025-11-25,2025-06-18,2025-03-26,2024-11-05)")},

	// ---- request bodies with members of unexpected types ----
	"odd-id-and-method-types": {status: 400, body: rpcErrorJSON(-32700, "Parse error: request body is not a valid JSON-RPC message"),
		why: "same status and code; one message for a body that is not JSON and one that is not JSON-RPC"},
	"odd-tool-name-type": {status: 200, why: requestShape + "; the message is the Go SDK's (shared.go:362)", event: failed(200, -32602),
		check: func(t *testing.T, _ *exchange, resp *httpResponse) {
			body := resp.JSON(t)
			message, _ := at(t, body, "error", "message").(string)
			if at(t, body, "error", "code") != float64(-32602) || at(t, body, "id") != "x" || !strings.HasPrefix(message, "handling 'tools/call': invalid params") {
				t.Errorf("want JSON-RPC error -32602 about invalid params for id x, got %s", resp.Body)
			}
		}},
	"odd-params-string": {status: 200, event: failed(200, -32602),
		why: "the Go SDK reads the message and refuses its params with -32602 (reference server: HTTP 400, -32700); it also answers the fractional id 1.5 as 1 (SDK jsonrpc2/messages.go:38-45)",
		check: func(t *testing.T, _ *exchange, resp *httpResponse) {
			body := resp.JSON(t)
			message, _ := at(t, body, "error", "message").(string)
			if at(t, body, "error", "code") != float64(-32602) || !strings.HasPrefix(message, "handling 'ping': invalid params") {
				t.Errorf("want JSON-RPC error -32602 about invalid params, got %s", resp.Body)
			}
		}},
	"odd-argument-keys": {same: true},

	// ---- what a 2026-07-28 client sends (the reference server refused it: no session) ----
	"new-protocol-discover": {status: 200, why: "decision 1: the 2026-07-28 revision is served", event: succeeded,
		check: func(t *testing.T, _ *exchange, resp *httpResponse) {
			want := mustJSON(t, `{"jsonrpc":"2.0","id":1,"result":{
				"resultType":"complete",
				"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"where-is-my-train-mta","version":"`+Version+`"}},
				"ttlMs":0,"cacheScope":"public",
				"supportedVersions":["2026-07-28","2025-11-25","2025-06-18","2025-03-26","2024-11-05"],
				"capabilities":`+noListChanges+`}}`)
			if d := diffJSON("", want, resp.JSON(t)); d != nil {
				t.Errorf("server/discover:\n%s", strings.Join(d, "\n"))
			}
		}},
	"new-protocol-tools-list": {status: 200, why: "decision 1: the 2026-07-28 revision is served", event: succeeded,
		check: func(t *testing.T, _ *exchange, resp *httpResponse) {
			// The same tools as an older client gets.
			got := resp.JSON(t)
			result := at(t, got, "result").(map[string]any)
			if result["resultType"] != "complete" || at(t, result, "_meta", "io.modelcontextprotocol/serverInfo", "name") != ServerName {
				t.Errorf("result lacks resultType and server info: %s", truncate(string(resp.Body), 300))
			}
			delete(result, "resultType")
			delete(result, "_meta")
			want := loadExchange(t, "tools-list").responseJSON(t)
			want.(map[string]any)["id"] = float64(1)
			if d := diffJSON("", want, undoSDKExtras(t, got)); d != nil {
				t.Errorf("tools differ from the reference server's tools/list:\n%s", strings.Join(d, "\n"))
			}
		}},
	"new-protocol-tools-call": {status: 200, why: "decision 1: the 2026-07-28 revision is served", event: succeeded,
		body:      fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"resultType":"complete","_meta":{"io.modelcontextprotocol/serverInfo":{"name":"where-is-my-train-mta","version":%q}},"content":[{"type":"text","text":%q}],"structuredContent":%s}}`, Version, okText, okText),
		toolLines: []string{`[Tool] find_station called`, `[Tool] find_station completed: 3 trip(s), 1 alert(s)`}},

	// ---- rate limit ----
	"rate-limit-request-1":    {elsewhere: "TestRateLimitHeadersMatchReference"},
	"rate-limit-request-100":  {elsewhere: "TestRateLimitHeadersMatchReference"},
	"rate-limit-request-101":  {elsewhere: "TestRateLimitHeadersMatchReference"},
	"rate-limit-invalid-json": {elsewhere: "TestRateLimitComesBeforeTheBody"},
	"rate-limit-options":      {same: true},
	"rate-limit-other-paths":  versionAnswer,
}

// noListChanges is what the server announces: its three features, without
// listChanged (the reference server said listChanged: true for each).
const noListChanges = `{"prompts":{},"resources":{},"tools":{}}`

// initializeAnswer: the recorded result with the new version and without
// listChanged.
var initializeAnswer = goAnswer{status: 200,
	why: "decision 8: version 2.1.3; decision 1: no session, so no Mcp-Session-Id; the lists never change, so listChanged is not announced (lead's decision)",
	check: func(t *testing.T, e *exchange, resp *httpResponse) {
		want := e.responseJSON(t)
		result := at(t, want, "result").(map[string]any)
		result["serverInfo"].(map[string]any)["version"] = Version
		if d := diffJSON("", mustJSON(t, `{"prompts":{"listChanged":true},"resources":{"listChanged":true},"tools":{"listChanged":true}}`), result["capabilities"]); d != nil {
			t.Fatalf("the recorded capabilities are not what this test assumes:\n%s", strings.Join(d, "\n"))
		}
		result["capabilities"] = mustJSON(t, noListChanges)
		if d := diffJSON("", want, resp.JSON(t)); d != nil {
			t.Errorf("initialize result differs beyond the version and listChanged:\n%s", strings.Join(d, "\n"))
		}
	}}

// versionAnswer: the recorded body with the new version.
var versionAnswer = goAnswer{status: 200, why: "decision 8: version 2.1.3",
	check: func(t *testing.T, e *exchange, resp *httpResponse) {
		want := e.responseJSON(t)
		want.(map[string]any)["version"] = Version
		if d := diffJSON("", want, resp.JSON(t)); d != nil {
			t.Errorf("body differs beyond the version:\n%s", strings.Join(d, "\n"))
		}
	}}

// undoSDKExtras takes what the Go SDK always adds to or leaves out of list and
// read results back out of a decoded Go answer, checking each such difference
// exactly, so that the rest can be compared with the recorded answer:
//
//   - results carry ttlMs: 0 and cacheScope: "public" (protocol.go:1264-1273,
//     written for every protocol version);
//   - a tool has no "execution" member (the Tool type has none); the
//     recorded lists have the default, {"taskSupport":"forbidden"};
//   - a prompt argument's "required": false is omitted (protocol.go:1631).
func undoSDKExtras(t *testing.T, body any) any {
	t.Helper()
	result, ok := at(t, body, "result").(map[string]any)
	if !ok {
		t.Fatalf("no result in %s", short(body))
	}
	if result["ttlMs"] != float64(0) || result["cacheScope"] != "public" {
		t.Errorf("want ttlMs 0 and cacheScope public, got %v and %v", result["ttlMs"], result["cacheScope"])
	}
	delete(result, "ttlMs")
	delete(result, "cacheScope")
	if list, ok := result["tools"].([]any); ok {
		for _, tool := range list {
			tool := tool.(map[string]any)
			if _, has := tool["execution"]; has {
				t.Errorf("tool %v has an execution member", tool["name"])
			}
			tool["execution"] = map[string]any{"taskSupport": "forbidden"}
		}
	}
	if list, ok := result["prompts"].([]any); ok {
		for _, prompt := range list {
			for _, arg := range prompt.(map[string]any)["arguments"].([]any) {
				arg := arg.(map[string]any)
				if _, has := arg["required"]; !has {
					arg["required"] = false
				}
			}
		}
	}
	return body
}

var (
	requestIDPattern = regexp.MustCompile(`"requestId":"[0-9a-f]{8}"`)
	timestampPattern = regexp.MustCompile(`"timestamp":"[^"]+"`)
)

// normalizeEvent zeroes what is random or timed in a logged request event, as
// the recorder did for the recorded events.
func normalizeEvent(line string) string {
	line = requestIDPattern.ReplaceAllString(line, `"requestId":"00000000"`)
	return timestampPattern.ReplaceAllString(line, `"timestamp":"2000-01-01T00:00:00.000Z"`)
}

// expectedEvent is the recorded event as this server logs it: without the
// members a client fills in, with unknown names as "other", with the route for
// the path, and with the given members replaced. The order of the members is
// kept.
func expectedEvent(t *testing.T, recordedEvent, overrides string) string {
	t.Helper()
	parsed, err := parseJSON([]byte(recordedEvent))
	if err != nil {
		t.Fatalf("recorded event is not JSON: %v", err)
	}
	event := parsed.(*compat.Object)
	for _, k := range []string{"mcpId", "toolArgs", "sessionId"} {
		event.Delete(k)
	}
	for k, known := range map[string]map[string]bool{"mcpMethod": mcpMethods, "toolName": calledNames} {
		if v, _ := event.Get(k); v != nil {
			name, _ := v.(string)
			event.Set(k, knownName(known, name))
		}
	}
	if path, ok := event.Get("path"); ok {
		event.Set("path", loggedPath(&http.Request{URL: &url.URL{Path: path.(string)}}))
	}
	if overrides != "" {
		changes, err := parseJSON([]byte(overrides))
		if err != nil {
			t.Fatalf("bad event overrides %s: %v", overrides, err)
		}
		for _, k := range changes.(*compat.Object).Keys() {
			if !event.Has(k) {
				t.Fatalf("event has no member %q", k)
			}
			v, _ := changes.(*compat.Object).Get(k)
			event.Set(k, v)
		}
	}
	return string(valJSON(event))
}

// withoutInput is the recorded tool lines without the arguments and the error
// messages, which this server does not log.
func withoutInput(lines []string) []string {
	var out []string
	for _, line := range lines {
		if before, _, found := strings.Cut(line, " called: {"); found {
			line = before + " called"
		} else if before, _, found := strings.Cut(line, " completed: error: "); found {
			line = before + " completed: error"
		}
		out = append(out, line)
	}
	return out
}

func TestExchangesAgainstReference(t *testing.T) {
	t.Setenv("MCP_ALLOWED_ORIGINS", "https://example.com") // the origin of the recorded preflight
	exchanges := loadExchanges(t)
	for name := range exchanges {
		if _, ok := answers[name]; !ok {
			t.Errorf("recorded exchange %q has no expected Go answer", name)
		}
	}
	for name, want := range answers {
		e, ok := exchanges[name]
		if !ok {
			t.Errorf("expected answer for %q, which is not recorded", name)
			continue
		}
		if want.elsewhere != "" {
			continue
		}
		if !want.same && want.why == "" && !want.sdkExtras {
			t.Errorf("%s: the answer differs from the reference server's without a reason", name)
		}
		t.Run(name, func(t *testing.T) {
			if name == "http-server-card" {
				t.Setenv("PORT", "39302") // the recorded server's port, for the card's URLs
			}
			var recordedBody any
			if e.Response.Body != nil {
				recordedBody = e.responseJSON(t)
			}
			// Resources answer what the reference server's did.
			resourceText := func(fallback string) func(context.Context) (string, error) {
				return func(context.Context) (string, error) {
					if strings.HasPrefix(name, "resource-") && recordedBody != nil {
						if text, ok := at(t, recordedBody, "result", "contents", 0, "text").(string); ok {
							return text, nil
						}
					}
					return fallback, nil
				}
			}
			ts := newTestServer(t, func(d *Deps) {
				d.LinesJSON = resourceText(linesText)
				d.MajorStationsJSON = resourceText(majorStationsText)
			})
			// The reference server ran the tool handler exactly when it logged a
			// "called" line. The fake then answers what that handler answered.
			handlerRan := len(e.Log.ToolLines) > 0
			if handlerRan {
				text := at(t, recordedBody, "result", "content", 0, "text").(string)
				isError, _ := at(t, recordedBody, "result").(map[string]any)["isError"].(bool)
				ts.tools.setAnswer(func(string, json.RawMessage) (tools.Result, error) {
					return tools.Result{Text: text, IsError: isError}, nil
				})
			}

			resp := ts.do(t, e.request(t))

			// ---- the answer ----
			switch {
			case want.same || want.sdkExtras:
				wantStatus := e.Response.Status
				if want.why != "" { // served where the reference server refused
					wantStatus = 200
				}
				if resp.Status != wantStatus {
					t.Errorf("status %d, want %d", resp.Status, wantStatus)
				}
				switch {
				case e.Response.Body != nil:
					got := resp.JSON(t)
					if want.sdkExtras {
						got = undoSDKExtras(t, got)
						if want.why != "" { // served where the reference server refused: compare with its tools/list
							recordedBody = loadExchange(t, "tools-list").responseJSON(t)
						}
					}
					if d := diffJSON("", recordedBody, got); d != nil {
						t.Errorf("body differs from the reference server's:\n%s", strings.Join(d, "\n"))
					}
				case e.Response.BodyText != nil:
					if string(resp.Body) != *e.Response.BodyText {
						t.Errorf("body %q, the reference server answered %q", resp.Body, *e.Response.BodyText)
					}
				default:
					if len(resp.Body) != 0 {
						t.Errorf("body %q, the reference server sent none", resp.Body)
					}
				}
				if want.why == "" {
					if got, wantType := resp.Header.Get("Content-Type"), e.Response.Headers["content-type"]; got != wantType {
						t.Errorf("Content-Type %q, the reference server sent %q", got, wantType)
					}
				}
			default:
				if resp.Status != want.status {
					t.Errorf("status %d, want %d; body %s", resp.Status, want.status, truncate(string(resp.Body), 300))
				}
				switch {
				case want.check != nil:
					want.check(t, e, resp)
				case want.body == "":
					if len(resp.Body) != 0 {
						t.Errorf("body %q, want none", resp.Body)
					}
				default:
					if d := diffJSON("", mustJSON(t, want.body), resp.JSON(t)); d != nil {
						t.Errorf("body:\n%s\ngot %s", strings.Join(d, "\n"), truncate(string(resp.Body), 600))
					}
				}
			}

			// ---- headers every answer carries ----
			for _, h := range []string{"access-control-allow-origin", "access-control-allow-methods", "access-control-allow-headers", "access-control-expose-headers"} {
				want := e.Response.Headers[h]
				path, _, _ := strings.Cut(strings.ToLower(e.Request.Path), "?")
				if h == "access-control-allow-origin" && strings.TrimSuffix(path, "/") == "/mcp" {
					// The reference server allowed every origin on /mcp too.
					want = e.Request.Headers["Origin"]
				}
				if got := resp.Header.Get(h); got != want {
					t.Errorf("%s: %q, want %q", h, got, want)
				}
			}
			if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
				t.Errorf("Mcp-Session-Id %q set by a stateless server", id)
			}
			underMCP := strings.HasPrefix(strings.ToLower(e.Request.Path), "/mcp") && e.Request.Method != "OPTIONS"
			if got := resp.Header.Get("RateLimit"); (got != "") != underMCP {
				t.Errorf("RateLimit header %q on %s %s", got, e.Request.Method, e.Request.Path)
			}

			// ---- the tool handler ----
			calls := ts.tools.Calls()
			wantLines := e.Log.ToolLines
			if want.toolLines != nil {
				wantLines = want.toolLines
			}
			wantLines = withoutInput(wantLines)
			if (len(calls) == 1) != (len(wantLines) > 0) {
				t.Errorf("tool handler called %d time(s), expected log lines %q", len(calls), wantLines)
			}
			var toolLines []string
			for _, line := range ts.stdout.Lines() {
				if strings.HasPrefix(line, "[Tool]") {
					toolLines = append(toolLines, line)
				}
			}
			if strings.Join(toolLines, "\n") != strings.Join(wantLines, "\n") {
				t.Errorf("tool log lines:\n got %q\nwant %q", toolLines, wantLines)
			}
			if errLines := ts.stderr.String(); errLines != "" {
				t.Errorf("unexpected error log: %s", errLines)
			}

			// ---- the request event ----
			var events []string
			for _, line := range ts.stdout.Lines() {
				if strings.HasPrefix(line, `{"requestId"`) {
					events = append(events, normalizeEvent(line))
				}
			}
			if e.Log.Event == nil { // a preflight: not logged
				if len(events) != 0 {
					t.Errorf("request logged, the reference server logged none: %s", events)
				}
				return
			}
			if len(events) != 1 {
				t.Fatalf("%d request events logged, want 1", len(events))
			}
			recordedEvent := *e.Log.Event
			if !strings.HasSuffix(recordedEvent, "}") {
				// The recorder cut an event too long to keep (90 KB of tool
				// arguments, which are not logged here). Compare what comes
				// before them; the rest is the outcome.
				before, _, _ := strings.Cut(recordedEvent, `,"toolArgs":`)
				wantEvent := expectedEvent(t, before+"}", "")
				wantEvent = strings.TrimSuffix(wantEvent, "}") + `,"clientType":"unknown","statusCode":200,"success":false,"errorCode":null,"errorMessage":"Tool returned an error","durationMs":0,"activeSessions":0}`
				if events[0] != wantEvent {
					t.Errorf("request event:\n got %s\nwant %s", truncate(events[0], 600), wantEvent)
				}
				return
			}
			if wantEvent := expectedEvent(t, recordedEvent, want.event); events[0] != wantEvent {
				t.Errorf("request event:\n got %s\nwant %s", events[0], wantEvent)
			}
		})
	}
}
