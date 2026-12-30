package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"whereismytrain/internal/env"
	"whereismytrain/internal/tools"
)

// ---- the /mcp endpoint, for a server without sessions ----

func TestMalformedJSONIsAJSONRPCErrorAndIsLogged(t *testing.T) {
	ts := newTestServer(t)
	resp := ts.post(t, `{broken`)
	if resp.Status != 400 || at(t, resp.JSON(t), "error", "code") != float64(-32700) {
		t.Fatalf("%d %s", resp.Status, resp.Body)
	}
	event := ts.lastEvent(t)
	if event["success"] != false || event["statusCode"] != float64(400) || event["errorCode"] != float64(-32700) {
		t.Errorf("event: %v", event)
	}
}

func TestOversizedBodyIsAJSONRPCError(t *testing.T) {
	ts := newTestServer(t)
	body := `{"text":"` + strings.Repeat("x", 110_000) + `"}`
	for _, chunked := range []bool{false, true} {
		req, err := http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range jsonHeaders {
			req.Header.Set(k, v)
		}
		if chunked {
			req.ContentLength = -1 // no Content-Length: the limit applies while reading
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var answer map[string]any
		err = json.NewDecoder(resp.Body).Decode(&answer)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 413 || at(t, answer, "error", "code") != float64(-32600) {
			t.Errorf("chunked=%v: %d %v (%v)", chunked, resp.StatusCode, answer, err)
		}
	}
	if len(ts.tools.Calls()) != 0 {
		t.Error("a tool was called")
	}
}

// The server keeps no table of sessions, so an id with a name that a lookup table
// may treat specially is like any other id: it is not read.
func TestSessionIDsNamedLikeObjectMembers(t *testing.T) {
	ts := newTestServer(t)
	for _, session := range []string{"constructor", "__proto__", "toString"} {
		headers := map[string]string{"Mcp-Session-Id": session}
		for k, v := range jsonHeaders {
			headers[k] = v
		}
		resp := ts.do(t, httpRequest{Method: "POST", Path: "/mcp", Headers: headers, Body: []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)})
		if resp.Status != 200 || len(at(t, resp.JSON(t), "result", "tools").([]any)) != 8 {
			t.Errorf("POST with session %q: %d", session, resp.Status)
		}
		for _, method := range []string{"GET", "DELETE"} {
			if resp := ts.do(t, httpRequest{Method: method, Path: "/mcp", Headers: headers}); resp.Status != 405 {
				t.Errorf("%s with session %q: %d", method, session, resp.Status)
			}
		}
	}
	if resp := ts.do(t, httpRequest{Method: "GET", Path: "/"}); resp.Status != 200 {
		t.Errorf("GET /: %d", resp.Status)
	}
}

func TestInitializeToolsListAndGoodbye(t *testing.T) {
	ts := newTestServer(t)
	if resp := ts.post(t, initializeBody("2025-03-26")); resp.Status != 200 {
		t.Fatalf("initialize: %d %s", resp.Status, resp.Body)
	}
	list := ts.post(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	listed := at(t, list.JSON(t), "result", "tools").([]any)
	if len(listed) != 8 {
		t.Fatalf("%d tools", len(listed))
	}
	for _, tool := range listed {
		if tool := tool.(map[string]any); tool["name"] == "station_transfers" {
			if at(t, tool, "inputSchema", "properties", "stop_id") == nil {
				t.Error("station_transfers has no stop_id")
			}
		}
	}
	// There is no session to end: DELETE says so, and nothing is lost by it.
	if resp := ts.do(t, httpRequest{Method: "DELETE", Path: "/mcp", Headers: jsonHeaders}); resp.Status != 405 {
		t.Errorf("DELETE: %d", resp.Status)
	}
	if resp := ts.post(t, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`); resp.Status != 200 {
		t.Errorf("tools/list after DELETE: %d", resp.Status)
	}
}

// A failure inside the transport must not leak details, and must not take the
// server down.
func TestAPanicBehindMCPIsAnInternalError(t *testing.T) {
	ts := newTestServer(t)
	var once sync.Once
	real := ts.app.mcp
	ts.app.mcp = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fail := false
		once.Do(func() { fail = true })
		if fail {
			panic("private stack details")
		}
		real.ServeHTTP(w, r)
	})

	resp := ts.post(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	want := mustJSON(t, `{"jsonrpc":"2.0","error":{"code":-32603,"message":"Internal error"},"id":null}`)
	if d := diffJSON("", want, resp.JSON(t)); resp.Status != 500 || d != nil {
		t.Errorf("%d %s", resp.Status, resp.Body)
	}
	if strings.Contains(string(resp.Body), "private") {
		t.Error("the answer repeats the panic")
	}
	if got := ts.stderr.String(); !strings.HasPrefix(got, "[HTTP] panic at http_test.go:") {
		t.Errorf("error log: %q", got)
	}
	if event := ts.lastEvent(t); event["statusCode"] != float64(500) || event["success"] != false || event["errorCode"] != float64(-32603) {
		t.Errorf("event: %v", event)
	}
	if resp := ts.post(t, `{"jsonrpc":"2.0","id":3,"method":"ping"}`); resp.Status != 200 {
		t.Errorf("next request: %d", resp.Status)
	}
}

func TestAToolFailureIsLoggedDespiteHTTP200(t *testing.T) {
	ts := newTestServer(t)
	ts.tools.setAnswer(func(string, json.RawMessage) (tools.Result, error) {
		return tools.Result{Text: `{"status":"error","data":null,"message":"Please provide a valid station name.","metadata":{"timestamp":1}}`, IsError: true}, nil
	})
	// Request id zero must be kept as 0, not read as "no id".
	resp := ts.post(t, `{"jsonrpc":"2.0","id":0,"method":"tools/call","params":{"name":"find_station","arguments":{"query":""}}}`)
	if resp.Status != 200 || at(t, resp.JSON(t), "result", "isError") != true || at(t, resp.JSON(t), "id") != float64(0) {
		t.Fatalf("%d %s", resp.Status, resp.Body)
	}
	if event := ts.lastEvent(t); event["success"] != false || event["errorMessage"] != "Tool returned an error" {
		t.Errorf("event: %v", event)
	}
}

func TestTransferStopIDPassesTheSchemas(t *testing.T) {
	ts := newTestServer(t)
	golden := loadExchange(t, "call-station-transfers-stop-id")
	text := at(t, golden.responseJSON(t), "result", "content", 0, "text").(string)
	ts.tools.setAnswer(func(string, json.RawMessage) (tools.Result, error) { return tools.Result{Text: text}, nil })

	resp := ts.post(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"station_transfers","arguments":{"stop_id":"635N"}}}`)
	body := resp.JSON(t).(map[string]any)
	if body["error"] != nil || at(t, body, "result").(map[string]any)["isError"] == true {
		t.Fatalf("%s", resp.Body)
	}
	if at(t, body, "result", "structuredContent", "data", "connections", 0, "stopId") != "R20" {
		t.Errorf("structuredContent: %s", truncate(string(resp.Body), 400))
	}
	if calls := ts.tools.Calls(); len(calls) != 1 || calls[0] != (toolCall{"station_transfers", `{"stop_id":"635N"}`}) {
		t.Errorf("calls: %v", calls)
	}
}

func TestInvalidArgumentsAreLoggedAsAFailure(t *testing.T) {
	ts := newTestServer(t)
	resp := ts.post(t, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nearest_station","arguments":{"lat":400,"lon":-74}}}`)
	if at(t, resp.JSON(t), "result", "isError") != true {
		t.Fatalf("%s", resp.Body)
	}
	if ts.lastEvent(t)["success"] != false {
		t.Errorf("event: %v", ts.lastEvent(t))
	}
	if len(ts.tools.Calls()) != 0 {
		t.Error("the tool was called with invalid arguments")
	}
}

// Nothing a client chooses reaches the log: not in the request event, not in
// the tool lines, not when the call fails, panics or is refused.
func TestInputIsNeverLogged(t *testing.T) {
	const secret, lat, lon = "zq-secret", "40.735912345", "-73.990612345"
	call := func(tool, arguments string) string {
		return `{"jsonrpc":"2.0","id":"` + secret + `","method":"tools/call","params":{"name":"` + tool + `","arguments":` + arguments + `}}`
	}
	search := call("find_station", `{"query":"`+secret+`"}`)
	near := call("nearest_station", `{"lat":`+lat+`,"lon":`+lon+`,"service_filter":["`+secret+`"]}`)
	refused := call("nearest_station", `{"lat":`+lat+`,"lon":`+lon+`,"limit":"`+secret+`"}`)
	misplaced := call("find_station", `{"query":"x","lat":`+lat+`,"`+secret+`":1}`)

	quote := func(_ string, args json.RawMessage) string { return secret + " " + string(args) }
	answers := map[string]func(string, json.RawMessage) (tools.Result, error){
		"success": nil,
		"tool error": func(name string, args json.RawMessage) (tools.Result, error) {
			text, _ := json.Marshal(map[string]any{"status": "error", "data": nil, "message": quote(name, args), "metadata": map[string]any{"timestamp": 1}})
			return tools.Result{Text: string(text), IsError: true}, nil
		},
		"schema mismatch": func(name string, args json.RawMessage) (tools.Result, error) {
			text, _ := json.Marshal(map[string]any{"status": quote(name, args)})
			return tools.Result{Text: string(text)}, nil
		},
		"failure": func(name string, args json.RawMessage) (tools.Result, error) {
			return tools.Result{}, errors.New(quote(name, args))
		},
		"panic": func(name string, args json.RawMessage) (tools.Result, error) { panic(quote(name, args)) },
	}
	for kind, answer := range answers {
		ts := newTestServer(t)
		if answer != nil {
			ts.tools.setAnswer(answer)
		}
		for _, body := range []string{search, near, refused, misplaced,
			call(secret, `{}`),
			`{"jsonrpc":"2.0","id":1,"method":"` + secret + `"}`,
			`{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"check_train_arrivals","arguments":{"station":"` + secret + `"}}}`,
			`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"subway://` + secret + `"}}`,
			`{"` + secret + `":`, `["` + secret + `"]`, `"` + secret + `"`,
		} {
			ts.post(t, body, "Mcp-Session-Id", secret, "User-Agent", secret)
		}
		ts.post(t, search, "MCP-Protocol-Version", secret)
		ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"`+secret+`","params":{`+newProtocolMeta+`}}`, newProtocolHeaders(secret, "")...)
		for _, path := range []string{"/" + secret, "/mcp/" + secret, "/mcp?q=" + secret + "&lat=" + lat} {
			ts.do(t, httpRequest{Method: "GET", Path: path})
		}
		ts.do(t, httpRequest{Method: "ZQ-SECRET", Path: "/mcp"})

		log := ts.stdout.String() + ts.stderr.String()
		for _, value := range []string{secret, "ZQ-SECRET", "zq-secre", lat, lon, "40.7359"} {
			if strings.Contains(log, value) {
				t.Errorf("%s: %q is in the log:\n%s", kind, value, log)
			}
		}
		// The tool itself does get the arguments, and its call is logged.
		if calls := ts.tools.Calls(); len(calls) != 3 || calls[0].Args != `{"query":"`+secret+`"}` || !strings.Contains(calls[1].Args, lat) {
			t.Errorf("%s: calls %v", kind, calls)
		}
		if !strings.Contains(log, "[Tool] nearest_station called\n") {
			t.Errorf("%s: tool line missing:\n%s", kind, log)
		}
	}
}

// What net/http logs by itself can hold a client address or a panic value.
func TestHTTPErrorLog(t *testing.T) {
	out := &lockedBuffer{}
	w := httpErrorLog{env.NewLogger(io.Discard, out)}
	fmt.Fprint(w, "http: panic serving 203.0.113.7:4711: union square\ngoroutine 1\n")
	fmt.Fprint(w, "http: Accept error: too many open files; retrying in 5ms\n")
	if got, want := out.String(), "[HTTP] server warning\n[HTTP] http: Accept error: too many open files; retrying in 5ms\n"; got != want {
		t.Errorf("logged %q, want %q", got, want)
	}
}

func TestOriginPolicy(t *testing.T) {
	t.Setenv("MCP_ALLOWED_ORIGINS", "https://trusted.test:444, *, null, https://other.test/path")
	out := &lockedBuffer{}
	handler := NewHandler(Deps{Env: &env.Env{Log: env.NewLogger(out, out)}})
	send := func(method, path string, origins ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://train.test"+path, strings.NewReader(pingBody))
		for k, v := range jsonHeaders {
			req.Header.Set(k, v)
		}
		for _, origin := range origins {
			req.Header.Add("Origin", origin)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	for _, path := range []string{"/mcp", "/MCP/"} {
		for _, method := range []string{"POST", "OPTIONS"} {
			for _, tc := range []struct {
				origins []string
				want    int
			}{
				{nil, 200}, {[]string{"https://train.test"}, 200}, {[]string{"https://trusted.test:444"}, 200},
				{[]string{"https://train.test.invalid"}, 403}, {[]string{"http://train.test"}, 403},
				{[]string{"https://trusted.test"}, 403}, {[]string{"null"}, 403}, {[]string{""}, 403},
				{[]string{"https://train.test", "https://train.test"}, 403}, {[]string{"https://other.test/path"}, 403},
			} {
				w := send(method, path, tc.origins...)
				wantOrigin := ""
				if tc.want == 200 && len(tc.origins) == 1 {
					wantOrigin = tc.origins[0]
				}
				if w.Code != tc.want || w.Header().Get("Access-Control-Allow-Origin") != wantOrigin || w.Header().Get("Vary") != "Origin" {
					t.Errorf("%s %s %q: %d %v", method, path, tc.origins, w.Code, w.Header())
				}
			}
		}
	}
	// Other paths stay open to every origin.
	for _, path := range []string{"/", "/.well-known/mcp/server-card.json"} {
		for _, method := range []string{"GET", "OPTIONS"} {
			if w := send(method, path, "https://elsewhere.test"); w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != "*" {
				t.Errorf("%s %s: %d %v", method, path, w.Code, w.Header())
			}
		}
	}
	if strings.Contains(out.String(), ".test") || !strings.Contains(out.String(), `"statusCode":403`) {
		t.Errorf("refused requests are logged without the origin:\n%s", out.String())
	}
}

func TestPreflightAllowsNewerMCPHeaders(t *testing.T) {
	ts := newTestServer(t)
	resp := ts.do(t, httpRequest{Method: "OPTIONS", Path: "/mcp", Headers: map[string]string{"Access-Control-Request-Headers": "mcp-protocol-version,x-client-feature"}})
	if resp.Status != 200 || !strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), "x-client-feature") {
		t.Errorf("%d %v", resp.Status, resp.Header)
	}
	if len(ts.stdout.Lines()) != 0 {
		t.Errorf("a preflight was logged: %s", ts.stdout.String())
	}
}

// ---- failures of the tool implementation ----

func TestToolErrorsAndPanicsGetTheGenericAnswer(t *testing.T) {
	for _, def := range protocol.Tools {
		generic := unavailableText[def.Name]
		if !strings.HasSuffix(generic, " temporarily unavailable. Please try again later.") {
			t.Errorf("%s: unexpected generic text %q", def.Name, generic)
		}
		arguments := "{}"
		if def.Name == "find_station" {
			arguments = `{"query":"canal"}`
		}
		request := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"` + def.Name + `","arguments":` + arguments + `}}`
		want := mustJSON(t, toolErrorJSON("9", generic))

		for kind, answer := range map[string]func(string, json.RawMessage) (tools.Result, error){
			"error": func(string, json.RawMessage) (tools.Result, error) {
				return tools.Result{Text: "ignored"}, errors.New("GTFS-RT feed ace: unexpected EOF")
			},
			"panic":         func(string, json.RawMessage) (tools.Result, error) { panic("index out of range [3] with length 2") },
			"panic (error)": func(string, json.RawMessage) (tools.Result, error) { panic(errors.New("nil map")) },
		} {
			ts := newTestServer(t)
			ts.tools.setAnswer(answer)
			resp := ts.post(t, request)
			if d := diffJSON("", want, resp.JSON(t)); resp.Status != 200 || d != nil {
				t.Errorf("%s %s: %d %s", def.Name, kind, resp.Status, resp.Body)
			}
			wantLog := map[string]string{
				"error":         "[Tool] " + def.Name + " error: internal error\n",
				"panic":         "[Tool] " + def.Name + " error: panic at http_test.go:",
				"panic (error)": "[Tool] " + def.Name + " error: panic at http_test.go:",
			}[kind]
			if got := ts.stderr.String(); !strings.HasPrefix(got, wantLog) || strings.Count(got, "\n") != 1 {
				t.Errorf("%s %s: error log %q, want %q", def.Name, kind, got, wantLog)
			}
			// The call was announced; no "completed" line follows a failure.
			var toolLines []string
			for _, line := range ts.stdout.Lines() {
				if strings.HasPrefix(line, "[Tool]") {
					toolLines = append(toolLines, line)
				}
			}
			if len(toolLines) != 1 || toolLines[0] != "[Tool] "+def.Name+" called" {
				t.Errorf("%s %s: tool lines %q", def.Name, kind, toolLines)
			}
			if event := ts.lastEvent(t); event["success"] != false || event["errorMessage"] != "Tool returned an error" || event["statusCode"] != float64(200) {
				t.Errorf("%s %s: event %v", def.Name, kind, event)
			}
			// And the server is still there.
			if resp := ts.post(t, `{"jsonrpc":"2.0","id":10,"method":"ping"}`); resp.Status != 200 {
				t.Errorf("%s %s: ping afterwards: %d", def.Name, kind, resp.Status)
			}
		}
	}
}

func TestNoToolImplementation(t *testing.T) {
	ts := newTestServer(t, func(d *Deps) { d.Tools = nil })
	resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_status"}}`)
	if at(t, resp.JSON(t), "result", "content", 0, "text") != unavailableText["service_status"] {
		t.Errorf("%s", resp.Body)
	}
}

// What the handler returns is passed on as it is: the text, and the same JSON
// as structuredContent. Characters that Go's encoder escapes by default must
// arrive as the same characters.
func TestToolResultIsPassedThrough(t *testing.T) {
	text := `{"status":"success","data":{"note":"<b>A & C</b> “delays” ` + "\u2028" + ` 🚇","n":[1.50,1e21,9007199254740993,-0.0]},"message":"m","metadata":{"timestamp":1798310546135}}`
	ts := newTestServer(t)
	ts.tools.setAnswer(func(string, json.RawMessage) (tools.Result, error) { return tools.Result{Text: text}, nil })
	resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_status"}}`)
	body := resp.JSON(t)
	if got := at(t, body, "result", "content", 0, "text"); got != text {
		t.Errorf("text changed:\n got %s\nwant %s", got, text)
	}
	if d := diffJSON("", mustJSON(t, text), at(t, body, "result", "structuredContent")); d != nil {
		t.Errorf("structuredContent is not the text, parsed:\n%s", strings.Join(d, "\n"))
	}
	// The numbers are not re-encoded on the way.
	if !strings.Contains(string(resp.Body), `"n":[1.50,1e21,9007199254740993,-0.0]`) {
		t.Errorf("structuredContent numbers were rewritten: %s", resp.Body)
	}
	if _, has := at(t, body, "result").(map[string]any)["isError"]; has {
		t.Errorf("isError present on a successful result")
	}
}

// Every tool declares an output schema, so a result that is not flagged as an
// error must carry structured content. A handler's text that is not JSON (or is
// JSON for null, false, 0, "") gives this error.
func TestResultWithoutStructuredContent(t *testing.T) {
	const (
		noStructure = "MCP error -32602: Output validation error: Tool service_status has an output schema but no structured content was provided"
		badShape    = "MCP error -32602: Output validation error: Invalid structured content for tool service_status"
	)
	cases := []struct {
		result tools.Result
		want   string // the text answered; "" means the handler's own
		isErr  bool
	}{
		{tools.Result{Text: "Service is fine"}, noStructure, true},
		{tools.Result{Text: ""}, noStructure, true},
		{tools.Result{Text: "null"}, noStructure, true},
		{tools.Result{Text: "false"}, noStructure, true},
		{tools.Result{Text: " 0.0 "}, noStructure, true},
		{tools.Result{Text: `""`}, noStructure, true},
		// JSON, but not the declared shape.
		{tools.Result{Text: "[]"}, badShape, true},
		{tools.Result{Text: `"text"`}, badShape, true},
		{tools.Result{Text: "7"}, badShape, true},
		{tools.Result{Text: "{}"}, badShape, true},
		// Flagged as an error by the handler: passed on whatever the text is.
		{tools.Result{Text: "not json", IsError: true}, "", true},
		{tools.Result{Text: "", IsError: true}, "", true},
		{tools.Result{Text: "null", IsError: true}, "", true},
		{tools.Result{Text: "{}", IsError: true}, "", true},
	}
	for _, c := range cases {
		ts := newTestServer(t)
		ts.tools.setAnswer(func(string, json.RawMessage) (tools.Result, error) { return c.result, nil })
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_status"}}`)
		result := at(t, resp.JSON(t), "result").(map[string]any)
		want := c.want
		if want == "" {
			want = c.result.Text
		}
		if got := at(t, result, "content", 0, "text"); got != want || (result["isError"] == true) != c.isErr {
			t.Errorf("%+v: answered %s", c.result, resp.Body)
		}
		_, structured := result["structuredContent"]
		wantStructured := c.want == "" && json.Valid([]byte(c.result.Text))
		if structured != wantStructured {
			t.Errorf("%+v: structuredContent present=%v, want %v: %s", c.result, structured, wantStructured, resp.Body)
		}
	}
}

// A successful result is checked against the tool's output schema. Unknown
// members pass; a missing or mistyped member fails the call, and the log says why.
func TestResultsAreCheckedAgainstTheOutputSchema(t *testing.T) {
	meta := `"message":"m","metadata":{"timestamp":1,"source":"s"}`
	cases := []struct {
		tool, text string
		problem    string // what is wrong with it; "" means the result passes
	}{
		{"service_status", `{"status":"success","data":{"line":"L","activeTrips":3},` + meta + `}`, ""},
		{"service_status", `{"status":"success","data":null,` + meta + `}`, ""},
		{"service_status", `{"status":"success","data":{"anything":{"goes":[1]}},` + meta + `,"extra":true}`, ""},
		{"service_status", `{"status":"success","data":{},"message":"m","metadata":{"timestamp":1,"extra":"x"}}`, ""},
		{"station_transfers", `{"status":"success","data":{"connections":[{"name":"A","stopId":"1","lines":["1"],"extra":1}]},` + meta + `}`, ""},
		{"service_status", `{"status":"ok","data":{},` + meta + `}`, "/properties/status"},
		{"service_status", `{"status":"success","data":{},"message":"m"}`, "metadata"},
		{"service_status", `{"status":"success","data":{},"message":"m","metadata":{"timestamp":"now"}}`, "/properties/metadata/properties/timestamp"},
		{"service_status", `{"status":"success","data":{"activeTrips":"3"},` + meta + `}`, "/properties/data"},
		{"service_status", `{"status":"success","data":[],` + meta + `}`, "/properties/data"},
		{"subway_alerts", `{"status":"success","data":{"total":1,"returned":1,"alerts":[{"header":"h"}]},` + meta + `}`, "/properties/data"},
		{"find_station", `{"status":"success","data":{"stations":[{"name":"x","stopIds":["1"],"lines":[],"borough":null,"accessibility":"some","accessibilityNotes":null}]},` + meta + `}`, "/properties/data"},
		{"nearest_station", `{"status":"success","data":[{"name":"x","stopId":"1","distance":"near","coordinates":{"lat":40.735912345,"lon":-73.990612345}}],` + meta + `}`, "/properties/data"},
	}
	for _, c := range cases {
		ts := newTestServer(t)
		ts.tools.setAnswer(func(string, json.RawMessage) (tools.Result, error) { return tools.Result{Text: c.text}, nil })
		arguments := "{}"
		if c.tool == "find_station" {
			arguments = `{"query":"x"}`
		}
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+c.tool+`","arguments":`+arguments+`}}`)
		result := at(t, resp.JSON(t), "result").(map[string]any)
		text := at(t, result, "content", 0, "text")
		errLog := ts.stderr.String()
		if c.problem == "" {
			if text != c.text || result["isError"] == true || result["structuredContent"] == nil || errLog != "" {
				t.Errorf("%s %s: refused: %s (log %q)", c.tool, c.text, resp.Body, errLog)
			}
			continue
		}
		if text != "MCP error -32602: Output validation error: Invalid structured content for tool "+c.tool || result["isError"] != true || result["structuredContent"] != nil {
			t.Errorf("%s %s: answered %s", c.tool, c.text, resp.Body)
		}
		prefix := "[Tool] " + c.tool + " error: result does not match the output schema"
		// No detail: it would quote the result.
		if errLog != prefix+"\n" {
			t.Errorf("%s %s (%s): error log %q", c.tool, c.text, c.problem, errLog)
		}
	}
}

// What the reference server's handlers really returned passes the check.
func TestRecordedResultsMatchTheOutputSchemas(t *testing.T) {
	checked := map[string]int{}
	for name, e := range loadExchanges(t) {
		if len(e.Log.ToolLines) == 0 {
			continue // the handler did not run
		}
		if e.Request.Body == nil {
			continue // a request stored as text
		}
		body := e.responseJSON(t)
		var tool string
		if err := json.Unmarshal(member(t, e.Request.Body, "params", "name"), &tool); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if at(t, body, "result").(map[string]any)["isError"] == true {
			continue // not checked
		}
		for _, def := range protocol.Tools {
			if def.Name == tool {
				if err := def.checkOutput(at(t, body, "result", "content", 0, "text").(string)); err != nil {
					t.Errorf("%s: the recorded %s result does not pass: %v", name, tool, err)
				}
				checked[tool]++
			}
		}
	}
	if len(checked) != len(protocol.Tools) {
		t.Errorf("recorded results checked for %d of %d tools: %v", len(checked), len(protocol.Tools), checked)
	}
}

// ---- resources ----

func TestResourceFailures(t *testing.T) {
	t.Run("error", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) {
			d.LinesJSON = func(context.Context) (string, error) { return "", errors.New("GTFS not loaded") }
		})
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"subway://lines"}}`)
		// A JSON-RPC internal error carrying the reason.
		want := mustJSON(t, `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"GTFS not loaded"}}`)
		if d := diffJSON("", want, resp.JSON(t)); resp.Status != 200 || d != nil {
			t.Errorf("%d %s", resp.Status, resp.Body)
		}
		if got := ts.stderr.String(); got != "[Resource] subway://lines error: GTFS not loaded\n" {
			t.Errorf("error log: %q", got)
		}
	})
	t.Run("panic", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) {
			d.MajorStationsJSON = func(context.Context) (string, error) { panic("nil pointer in describeComplex") }
		})
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"subway://major-stations"}}`)
		want := mustJSON(t, `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"Internal error"}}`)
		if d := diffJSON("", want, resp.JSON(t)); resp.Status != 200 || d != nil {
			t.Errorf("%d %s", resp.Status, resp.Body)
		}
		if got := ts.stderr.String(); !strings.HasPrefix(got, "[MCP] resources/read panic at http_test.go:") {
			t.Errorf("error log: %q", got)
		}
		if resp := ts.post(t, `{"jsonrpc":"2.0","id":2,"method":"ping"}`); resp.Status != 200 {
			t.Errorf("ping afterwards: %d", resp.Status)
		}
	})
	t.Run("not configured", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.LinesJSON = nil })
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"subway://lines"}}`)
		if at(t, resp.JSON(t), "error", "code") != float64(-32603) {
			t.Errorf("%s", resp.Body)
		}
	})
}

// ---- answers stay small whatever is sent ----

func TestAnswersToBadInputAreBounded(t *testing.T) {
	big := strings.Repeat("x", 90_000)
	// Answers written here never repeat what was sent. Protocol errors worded
	// by the SDK may quote the start of it; they are cut to a few hundred bytes.
	cases := []struct {
		what, body string
		sdkWorded  bool
	}{
		{"unknown tool name", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + big + `","arguments":{}}}`, false},
		{"unknown tool, odd name", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"<script>alert(1)</script>","arguments":{}}}`, false},
		{"wrong type", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find_station","arguments":{"query":["` + big + `"]}}}`, false},
		{"bad enum", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"subway_alerts","arguments":{"category":"` + big + `"}}}`, false},
		{"too long", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"next_trains","arguments":{"to_stop_id":"` + big + `"}}}`, false},
		{"unknown key", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_status","arguments":{"` + big + `":1}}}`, false},
		{"arguments not an object", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_status","arguments":"` + big + `"}}`, false},
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"` + big + `"}`, false},
		{"unknown notification", `{"jsonrpc":"2.0","method":"notifications/` + big + `"}`, false},
		{"unknown resource", `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"subway://` + big + `"}}`, false},
		{"not a JSON-RPC message", `{"hello":"` + big + `"}`, false},
		{"unsupported version in _meta", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"` + big + `"}}}`, false},
		{"tool name not a string", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":["` + big + `"]}}`, true},
		{"unknown prompt", `{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"` + big + `"}}`, true},
		{"prompt argument type", `{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"check_train_arrivals","arguments":{"station":["` + big + `"]}}}`, true},
		{"params not an object", `{"jsonrpc":"2.0","id":1,"method":"ping","params":"` + big + `"}`, true},
	}
	for _, c := range cases {
		ts := newTestServer(t)
		resp := ts.post(t, c.body)
		if len(resp.Body) > 600 {
			t.Errorf("%s: answer of %d bytes: %s…", c.what, len(resp.Body), resp.Body[:200])
		}
		if !c.sdkWorded && (strings.Contains(string(resp.Body), "xxxxxxxx") || strings.Contains(string(resp.Body), "script")) {
			t.Errorf("%s: the answer repeats the input: %s", c.what, truncate(string(resp.Body), 300))
		}
		if len(resp.Body) > 0 {
			resp.JSON(t)
		}
		if len(ts.tools.Calls()) != 0 && c.what != "unknown key" {
			t.Errorf("%s: a tool was called", c.what)
		}
	}
	// Long protocol-version and encoding headers are not repeated at length either.
	ts := newTestServer(t)
	resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "MCP-Protocol-Version", "1999-"+strings.Repeat("9", 5000))
	if resp.Status != 400 || len(resp.Body) > 400 {
		t.Errorf("long protocol version: %d, %d bytes", resp.Status, len(resp.Body))
	}
	resp = ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Content-Encoding", strings.Repeat("z", 5000))
	if resp.Status != 415 || len(resp.Body) > 400 {
		t.Errorf("long content encoding: %d, %d bytes", resp.Status, len(resp.Body))
	}
}

// The unknown key case above must still run the tool: unknown keys are dropped.
func TestUnknownArgumentsAreDropped(t *testing.T) {
	ts := newTestServer(t)
	resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"next_trains","arguments":{"to":"canal st","bogus":{"deep":[1,2]},"station":"union sq","limit":3,"__proto__":{"x":1}}}}`)
	if at(t, resp.JSON(t), "result").(map[string]any)["isError"] == true {
		t.Fatalf("%s", resp.Body)
	}
	// Known keys only, in the schema's order.
	if calls := ts.tools.Calls(); len(calls) != 1 || calls[0].Args != `{"station":"union sq","limit":3,"to":"canal st"}` {
		t.Errorf("calls: %v", calls)
	}
}

// ---- compressed and oddly declared bodies ----

func TestCompressedBodiesAreRefused(t *testing.T) {
	ts := newTestServer(t)
	for _, encoding := range []string{"gzip", "deflate", "br", "GZIP", "zstd", "identity, gzip"} {
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Content-Encoding", encoding)
		want := mustJSON(t, rpcErrorJSON(-32600, "Invalid request: unsupported content encoding"))
		if d := diffJSON("", want, resp.JSON(t)); resp.Status != 415 || d != nil {
			t.Errorf("Content-Encoding %s: %d %s", encoding, resp.Status, resp.Body)
		}
	}
	for _, encoding := range []string{"identity", "Identity", ""} {
		if resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Content-Encoding", encoding); resp.Status != 200 {
			t.Errorf("Content-Encoding %q: %d %s", encoding, resp.Status, resp.Body)
		}
	}
}

// ---- pages ----

func TestServerCardAddressComesFromTheEnvironment(t *testing.T) {
	ts := newTestServer(t)
	card := func() any {
		return ts.do(t, httpRequest{Method: "GET", Path: "/.well-known/mcp/server-card.json"}).JSON(t)
	}
	t.Setenv("PORT", "")
	t.Setenv("RAILWAY_PUBLIC_DOMAIN", "")
	if got := card(); at(t, got, "url") != "http://localhost:3000" || at(t, got, "transport", "endpoint") != "http://localhost:3000/mcp" {
		t.Errorf("default: %v", at(t, got, "url"))
	}
	t.Setenv("PORT", "8080")
	if got := card(); at(t, got, "url") != "http://localhost:8080" {
		t.Errorf("PORT: %v", at(t, got, "url"))
	}
	t.Setenv("RAILWAY_PUBLIC_DOMAIN", "whereismytrainmcp-production.up.railway.app")
	got := card()
	if at(t, got, "url") != "https://whereismytrainmcp-production.up.railway.app" || at(t, got, "transport", "endpoint") != "https://whereismytrainmcp-production.up.railway.app/mcp" {
		t.Errorf("Railway: %v", at(t, got, "url"))
	}
	// The MTA's terms: nothing here may call the data live or real-time.
	text := string(ts.do(t, httpRequest{Method: "GET", Path: "/.well-known/mcp/server-card.json"}).Body)
	for _, claim := range []string{"real-time", "Real-time", "live "} {
		if strings.Contains(text, claim) {
			t.Errorf("the server card says %q", claim)
		}
	}
	if !strings.Contains(text, "(may not be real time)") {
		t.Error("the server card does not say the data may not be real time")
	}
}

func TestOwnJSONIsNotHTMLEscaped(t *testing.T) {
	ts := newTestServer(t)
	body := string(ts.do(t, httpRequest{Method: "GET", Path: "/.well-known/mcp/server-card.json"}).Body)
	if !strings.Contains(body, "the MTA's suggested alternative route") || strings.Contains(body, `\u0027`) || strings.Contains(body, `\u003c`) {
		t.Errorf("card is escaped: %s", truncate(body, 300))
	}
}

// ---- the request log ----

// eventLine returns the last request event exactly as logged.
func eventLine(t *testing.T, ts *testServer) string {
	t.Helper()
	lines := ts.stdout.Lines()
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], `{"requestId"`) {
			return requestIDPattern.ReplaceAllString(lines[i], `"requestId":"00000000"`)
		}
	}
	t.Fatalf("no request event in:\n%s", ts.stdout.String())
	return ""
}

func TestRequestEventLines(t *testing.T) {
	ts := newTestServer(t)
	userAgent := []string{"User-Agent", "claude-code/2.1.0 (cli)", "Mcp-Session-Id", "ee3b853a-0000-4000-8000-000000000000"}

	// A tool call that takes 74 ms.
	ts.tools.setAnswer(func(string, json.RawMessage) (tools.Result, error) {
		ts.clock.Advance(74 * time.Millisecond)
		return tools.Result{Text: okText}, nil
	})
	ts.post(t, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"next_trains","arguments":{"station":"times square"}}}`, userAgent...)
	want := `{"requestId":"00000000","timestamp":"2026-12-26T18:00:00.074Z","method":"POST","path":"/mcp","mcpMethod":"tools/call","toolName":"next_trains","clientType":"claude-desktop","statusCode":200,"success":true,"errorCode":null,"errorMessage":null,"durationMs":74,"activeSessions":0}`
	if got := eventLine(t, ts); got != want {
		t.Errorf("tool call:\n got %s\nwant %s", got, want)
	}

	// A tool call that fails.
	ts.tools.setAnswer(func(string, json.RawMessage) (tools.Result, error) { return tools.Result{}, errors.New("no feeds") })
	ts.post(t, `{"jsonrpc":"2.0","id":"req-4","method":"tools/call","params":{"name":"nearest_station","arguments":{"lat":40.75,"lon":-73.99,"radius":500}}}`)
	want = `{"requestId":"00000000","timestamp":"2026-12-26T18:00:00.074Z","method":"POST","path":"/mcp","mcpMethod":"tools/call","toolName":"nearest_station","clientType":"unknown","statusCode":200,"success":false,"errorCode":null,"errorMessage":"Tool returned an error","durationMs":0,"activeSessions":0}`
	if got := eventLine(t, ts); got != want {
		t.Errorf("tool error:\n got %s\nwant %s", got, want)
	}

	// A JSON-RPC error.
	ts.post(t, `{"jsonrpc":"2.0","id":5,"method":"prompts/get","params":{"name":"no_such_prompt"}}`, "User-Agent", "node")
	want = `{"requestId":"00000000","timestamp":"2026-12-26T18:00:00.074Z","method":"POST","path":"/mcp","mcpMethod":"prompts/get","toolName":"other","clientType":"mcp-client","statusCode":200,"success":false,"errorCode":-32602,"errorMessage":"JSON-RPC request failed","durationMs":0,"activeSessions":0}`
	if got := eventLine(t, ts); got != want {
		t.Errorf("JSON-RPC error:\n got %s\nwant %s", got, want)
	}

	// A body that is not JSON.
	ts.post(t, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"nearest_station","arguments":{"lat":40.75,`, "User-Agent", "curl/8.7.1")
	want = `{"requestId":"00000000","timestamp":"2026-12-26T18:00:00.074Z","method":"POST","path":"/mcp","mcpMethod":null,"toolName":null,"clientType":"curl","statusCode":400,"success":false,"errorCode":-32700,"errorMessage":"JSON-RPC request failed","durationMs":0,"activeSessions":0}`
	if got := eventLine(t, ts); got != want {
		t.Errorf("unparseable body:\n got %s\nwant %s", got, want)
	}

	// A page, by a browser.
	ts.do(t, httpRequest{Method: "GET", Path: "/?utm=1", Headers: map[string]string{"User-Agent": "Mozilla/5.0 (Macintosh) Chrome/131"}})
	want = `{"requestId":"00000000","timestamp":"2026-12-26T18:00:00.074Z","method":"GET","path":"/","mcpMethod":null,"toolName":null,"clientType":"browser","statusCode":200,"success":true,"errorCode":null,"errorMessage":null,"durationMs":0,"activeSessions":0}`
	if got := eventLine(t, ts); got != want {
		t.Errorf("page:\n got %s\nwant %s", got, want)
	}

	// Each request got its own id: 8 hexadecimal characters.
	seen := map[string]bool{}
	for _, event := range ts.requestEvents(t) {
		id, _ := event["requestId"].(string)
		if len(id) != 8 || strings.Trim(id, "0123456789abcdef") != "" || seen[id] {
			t.Errorf("request id %q", id)
		}
		seen[id] = true
	}
}

func TestLargeResponsesAreNotReadForTheLog(t *testing.T) {
	// Over 128 KB the response is not read for the log, so a tool error in it
	// goes unnoticed there. Kept for compatibility with version 1.x.
	ts := newTestServer(t)
	ts.tools.setAnswer(func(string, json.RawMessage) (tools.Result, error) {
		return tools.Result{Text: `{"status":"error","message":"` + strings.Repeat("y", 140_000) + `"}`, IsError: true}, nil
	})
	resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_status"}}`)
	if at(t, resp.JSON(t), "result", "isError") != true {
		t.Fatalf("%s", truncate(string(resp.Body), 200))
	}
	if event := ts.lastEvent(t); event["success"] != true || event["errorMessage"] != nil {
		t.Errorf("event: %v", event)
	}
}

// Addresses are for the rate limit only.
func TestAddressesAreNeverLogged(t *testing.T) {
	ts := newTestServer(t)
	ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "X-Forwarded-For", "203.0.113.7, 100.64.0.3", "X-Real-IP", "203.0.113.7")
	log := ts.stdout.String() + ts.stderr.String()
	for _, address := range []string{"203.0.113.7", "100.64.0.3", "127.0.0.1"} {
		if strings.Contains(log, address) {
			t.Errorf("the log contains %s:\n%s", address, log)
		}
	}
}

// NewHandler works with nothing but a tool implementation: the clock and the
// log have defaults, and a handler can be used without a listening server.
func TestNewHandlerWithMinimalDeps(t *testing.T) {
	h := NewHandler(Deps{Tools: &fakeTools{}})
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		for k, v := range jsonHeaders {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := call("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_status"}}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"structuredContent"`) {
		t.Errorf("tools/call: %d %s", rec.Code, rec.Body)
	}
	if rec := call("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"subway://lines"}}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"code":-32603`) {
		t.Errorf("resources/read without a source: %d %s", rec.Code, rec.Body)
	}
	if rec := call("GET", "/", ""); rec.Code != 200 {
		t.Errorf("GET /: %d", rec.Code)
	}
}

// Paths are matched as they were sent, and logged as the route they match.
func TestPathsAreLoggedAsRoutes(t *testing.T) {
	ts := newTestServer(t)
	if resp := ts.do(t, httpRequest{Method: "GET", Path: "/caf%C3%A9%20menu?x=%20"}); resp.Status != 404 {
		t.Errorf("status %d", resp.Status)
	}
	if got := ts.lastEvent(t)["path"]; got != "other" {
		t.Errorf("logged path %v", got)
	}
	// An encoded slash does not make another path of /mcp.
	if resp := ts.do(t, httpRequest{Method: "POST", Path: "/mcp%2F", Headers: jsonHeaders, Body: []byte(pingBody)}); resp.Status != 404 {
		t.Errorf("/mcp%%2F: %d", resp.Status)
	}
}

func TestTruncateKeepsWholeCharacters(t *testing.T) {
	for _, c := range []struct {
		in   string
		max  int
		want string
	}{
		{"abc", 5, "abc"}, {"abcdef", 3, "abc"}, {"héllo", 2, "h"}, {"héllo", 3, "hé"}, {"🚇🚇", 5, "🚇"}, {"🚇", 3, ""}, {"", 0, ""},
	} {
		if got := truncate(c.in, c.max); got != c.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
	if got := shorten("héllo", 3); got != "hé…" {
		t.Errorf("shorten: %q", got)
	}
	if got := shorten("abc", 3); got != "abc" {
		t.Errorf("shorten: %q", got)
	}
}

func TestBoundRPCError(t *testing.T) {
	long := strings.Repeat("m", 5000)
	// A long message is cut; the id, the code and small data stay.
	got := string(boundRPCError([]byte(`{"jsonrpc":"2.0","id":"abc","error":{"code":-32602,"message":"` + long + `","data":{"uri":"x"}}}`)))
	want := `{"jsonrpc":"2.0","id":"abc","error":{"code":-32602,"message":"` + strings.Repeat("m", 300) + `…","data":{"uri":"x"}}}`
	if got != want {
		t.Errorf("long message:\n got %s\nwant %s", truncate(got, 500), truncate(want, 500))
	}
	// Large data goes; a missing id becomes null.
	got = string(boundRPCError([]byte(`{"jsonrpc":"2.0","error":{"code":-32602,"message":"Resource not found","data":{"uri":"` + long + `"}}}`)))
	if got != `{"jsonrpc":"2.0","id":null,"error":{"code":-32602,"message":"Resource not found"}}` {
		t.Errorf("large data: %s", truncate(got, 300))
	}
	// Results, batches and anything unreadable are left alone.
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"` + long + `"}]}}`,
		`[{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"` + long + `"}}]`,
		`not json ` + long,
	} {
		if got := string(boundRPCError([]byte(body))); got != body {
			t.Errorf("changed: %s", truncate(body, 80))
		}
	}
}

func TestPlainTextFromTheSDKBecomesJSONRPC(t *testing.T) {
	cases := []struct {
		status   int
		text     string
		want     string
		errorLog string
	}{
		{403, "Forbidden: invalid Host header \"x\"\n", rpcErrorJSON(-32000, `Forbidden: invalid Host header "x"`), ""},
		{400, "first line\nsecond line\n", rpcErrorJSON(-32000, "first line"), ""},
		{409, "", rpcErrorJSON(-32000, "Conflict"), ""},
		{400, strings.Repeat("a", 5000), rpcErrorJSON(-32000, strings.Repeat("a", 300)+"…"), ""},
		{500, "failed connection\n", rpcErrorJSON(-32603, "Internal error"), "[MCP] HTTP 500\n"},
	}
	for _, c := range cases {
		ts := newTestServer(t)
		ts.app.mcp = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, c.text, c.status) })
		resp := ts.post(t, pingBody)
		if d := diffJSON("", mustJSON(t, c.want), resp.JSON(t)); resp.Status != c.status || d != nil {
			t.Errorf("%d %q: answered %d %s", c.status, truncate(c.text, 40), resp.Status, truncate(string(resp.Body), 200))
		}
		if got := resp.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("%d: Content-Type %q", c.status, got)
		}
		if got := ts.stderr.String(); got != c.errorLog {
			t.Errorf("%d: error log %q, want %q", c.status, got, c.errorLog)
		}
	}
}

// A client of an older protocol version that hangs up while its tool call is
// running: the SDK lets the call run to its end, and the request is logged as
// 499. See cancel_test.go for 2026-07-28 clients.
func TestClientDisconnectDuringAToolCall(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	toolContextErr := make(chan error, 1)
	ts := newTestServer(t)
	ts.tools.setAnswer(func(string, json.RawMessage) (tools.Result, error) {
		close(entered)
		<-release
		return tools.Result{Text: okText}, nil
	})
	// The fake does not see the context; a second implementation does.
	ts.app.d.Tools = contextRecorder{ts.tools, toolContextErr}
	// The server's view of the connection, to know when it has seen the hang-up.
	serverSide := make(chan context.Context, 1)
	sdk := ts.app.mcp
	ts.app.mcp = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverSide <- r.Context()
		sdk.ServeHTTP(w, r)
	})

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, "POST", ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_status"}}`))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range jsonHeaders {
		req.Header.Set(k, v)
	}
	clientDone := make(chan error, 1)
	go func() {
		_, err := http.DefaultClient.Do(req)
		clientDone <- err
	}()
	<-entered
	cancel()
	if err := <-clientDone; err == nil {
		t.Fatal("the client got an answer")
	}
	select {
	case <-(<-serverSide).Done(): // the server has noticed
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not notice the closed connection")
	}
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for ts.eventCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the request was not logged")
		}
		time.Sleep(time.Millisecond)
	}
	if event := ts.lastEvent(t); event["statusCode"] != float64(499) || event["success"] != false || event["toolName"] != "service_status" {
		t.Errorf("event: %v", event)
	}
	if err := <-toolContextErr; err != nil {
		t.Errorf("the tool's context was cancelled when the client left: %v", err)
	}
	if !strings.Contains(ts.stdout.String(), "[Tool] service_status completed: 3 trip(s), 1 alert(s)") {
		t.Errorf("the call did not complete:\n%s", ts.stdout.String())
	}
}

// contextRecorder reports the state of the context a tool call was given, at
// the end of the call.
type contextRecorder struct {
	next tools.Caller
	err  chan error
}

func (c contextRecorder) Call(ctx context.Context, name string, args json.RawMessage) (tools.Result, error) {
	result, err := c.next.Call(ctx, name, args)
	c.err <- ctx.Err()
	return result, err
}

// A tool with a name that a lookup table may treat specially is unknown, like any
// other.
func TestUnknownToolNamedLikeAnObjectMember(t *testing.T) {
	ts := newTestServer(t)
	for _, name := range []string{"toString", "constructor", "__proto__"} {
		resp := ts.post(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"`+name+`","arguments":{}}}`)
		if d := diffJSON("", mustJSON(t, toolErrorJSON("2", "MCP error -32602: Tool "+name+" not found")), resp.JSON(t)); d != nil {
			t.Errorf("%s: %s", name, resp.Body)
		}
	}
	if len(ts.tools.Calls()) != 0 {
		t.Error("a tool was called")
	}
}

// The SDK's own warnings and errors are not dropped: each is a line in the error
// log with its place in the code. Its routine records (one per request on a
// stateless server) are dropped.
func TestSDKLogHandler(t *testing.T) {
	out := &lockedBuffer{}
	logger := newSDKLogger(env.NewLogger(io.Discard, out))

	logger.Debug("server connecting")
	logger.Info("server session connected", "session_id", "abc")
	if got := out.String(); got != "" {
		t.Errorf("routine records were logged: %q", got)
	}

	logger.Warn("failed to write response", "method", "tools/call", "id", 7, "error", errors.New("broken pipe"))
	logger.Error("method invalid", "method", "no/such")
	logger.Error("duplicate initialize request")
	logger.With("session_id", "s1").Error("server\nconnect\tfailed", "error", "line one\nline two")
	want := regexp.MustCompile(`^\[MCP\] sdk: WARN http_test\.go:\d+ method=tools/call
\[MCP\] sdk: ERROR http_test\.go:\d+ method=other
\[MCP\] sdk: ERROR http_test\.go:\d+
\[MCP\] sdk: ERROR http_test\.go:\d+
$`)
	if got := out.String(); !want.MatchString(got) {
		t.Errorf("logged:\n%s", got)
	}
}

// A message the SDK really logs, reaching the error log through the server.
func TestSDKWarningsReachTheErrorLog(t *testing.T) {
	ts := newTestServer(t)
	// A 2026-07-28 client calling a method that revision removed.
	ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"ping","params":{`+newProtocolMeta+`}}`, newProtocolHeaders("ping", "")...)
	if got := ts.stderr.String(); !strings.HasPrefix(got, "[MCP] sdk: ERROR server.go:") || !strings.HasSuffix(got, " method=ping\n") {
		t.Errorf("error log: %q", got)
	}

	// Ordinary traffic logs nothing there.
	ts.stderr.Reset()
	ts.post(t, initializeBody("2025-06-18"))
	ts.post(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "MCP-Protocol-Version", "2025-06-18")
	ts.post(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"service_status"}}`, "MCP-Protocol-Version", "2025-06-18")
	ts.post(t, `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{`+newProtocolMeta+`}}`, newProtocolHeaders("tools/list", "")...)
	if got := ts.stderr.String(); got != "" {
		t.Errorf("error log after ordinary requests: %q", got)
	}
}

// A batch would be many calls for one count against the rate limit.
func TestBatchesAreRefused(t *testing.T) {
	ts := newTestServer(t)
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_status","arguments":{}}}`
	for _, body := range []string{"[" + call + "," + call + "]", " \n[" + call + "]"} {
		resp := ts.post(t, body)
		if want := rpcErrorJSON(-32600, "Invalid request: batches are not supported"); resp.Status != 400 || string(resp.Body) != want {
			t.Errorf("%d %s", resp.Status, resp.Body)
		}
	}
	if calls := ts.tools.Calls(); len(calls) != 0 {
		t.Errorf("a batch reached the tools: %v", calls)
	}
}

func TestNextTrainsRejectsUnrecognizedDestination(t *testing.T) {
	ts := newTestServer(t)
	resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"next_trains","arguments":{"station":"Union Square","destination":"Canal St"}}}`)
	if at(t, resp.JSON(t), "result").(map[string]any)["isError"] != true || !strings.Contains(string(resp.Body), "use to ") || len(ts.tools.Calls()) != 0 {
		t.Fatalf("%s", resp.Body)
	}
}
