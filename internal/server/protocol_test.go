package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"whereismytrain/internal/compat"
)

// What the model sees must not change: the tools, prompts and resources the
// server lists are compared with the recorded lists of the reference server
// (see exchange_test.go).

// ordered renders decoded JSON keeping the order of object members, so that two
// values can be compared including that order (which a model reads too).
func ordered(t *testing.T, raw []byte) string {
	t.Helper()
	v, err := parseJSON(raw)
	if err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	return string(valJSON(v))
}

// member returns the raw JSON of obj[key] where obj is a JSON object text.
func member(t *testing.T, raw []byte, path ...string) []byte {
	t.Helper()
	for _, key := range path {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("not an object at %q: %v", key, err)
		}
		raw = obj[key]
	}
	return raw
}

func elements(t *testing.T, raw []byte) []json.RawMessage {
	t.Helper()
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("not an array: %v", err)
	}
	return list
}

func TestToolsListIsTheReferenceOne(t *testing.T) {
	golden := loadExchange(t, "tools-list")
	ts := newTestServer(t)
	resp := ts.do(t, golden.request(t))
	if resp.Status != 200 {
		t.Fatalf("status %d: %s", resp.Status, resp.Body)
	}

	// Everything, member order aside (with the SDK's documented extras undone).
	if d := diffJSON("", golden.responseJSON(t), undoSDKExtras(t, resp.JSON(t))); d != nil {
		t.Fatalf("tools/list differs from the reference server's:\n%s", strings.Join(d, "\n"))
	}

	// The tools in the same order, and inside each schema the members in the
	// same order: property order is part of what the model reads.
	want := elements(t, member(t, golden.Response.Body, "result", "tools"))
	got := elements(t, member(t, resp.Body, "result", "tools"))
	if len(got) != 8 || len(want) != 8 {
		t.Fatalf("%d tools, the reference server listed %d; want 8", len(got), len(want))
	}
	for i := range want {
		name := string(member(t, want[i], "name"))
		if g := string(member(t, got[i], "name")); g != name {
			t.Errorf("tool %d is %s, the reference server listed %s", i, g, name)
			continue
		}
		for _, schema := range []string{"inputSchema", "outputSchema"} {
			if g, w := ordered(t, member(t, got[i], schema)), ordered(t, member(t, want[i], schema)); g != w {
				t.Errorf("%s %s differs in content or member order:\n got %s\nwant %s", name, schema, g, w)
			}
		}
		for _, text := range []string{"title", "description"} {
			if g, w := string(member(t, got[i], text)), string(member(t, want[i], text)); g != w {
				t.Errorf("%s %s:\n got %s\nwant %s", name, text, g, w)
			}
		}
	}
}

func TestPromptsListIsTheReferenceOne(t *testing.T) {
	golden := loadExchange(t, "prompts-list")
	ts := newTestServer(t)
	resp := ts.do(t, golden.request(t))
	if d := diffJSON("", golden.responseJSON(t), undoSDKExtras(t, resp.JSON(t))); d != nil {
		t.Fatalf("prompts/list differs from the reference server's:\n%s", strings.Join(d, "\n"))
	}
	// In the same order (the SDK alone would sort them by name).
	var names []string
	for _, p := range at(t, resp.JSON(t), "result", "prompts").([]any) {
		names = append(names, p.(map[string]any)["name"].(string))
	}
	if got := strings.Join(names, ","); got != "check_train_arrivals,check_service_alerts,check_elevator_status" {
		t.Errorf("prompt order: %s", got)
	}
}

func TestResourcesListIsTheReferenceOne(t *testing.T) {
	golden := loadExchange(t, "resources-list")
	ts := newTestServer(t)
	resp := ts.do(t, golden.request(t))
	if d := diffJSON("", golden.responseJSON(t), undoSDKExtras(t, resp.JSON(t))); d != nil {
		t.Fatalf("resources/list differs from the reference server's:\n%s", strings.Join(d, "\n"))
	}
	if got := ordered(t, member(t, resp.Body, "result", "resources")); !strings.HasPrefix(got, `[{"description":"NYC Subway Lines Reference"`) {
		t.Errorf("subway://lines is not listed first: %s", got)
	}
}

// The embedded file is the recording: someone editing a description in
// protocol.json changes what the model sees, and must make the same change in
// the recorded tools-list, prompts-list or resources-list exchange.
func TestEmbeddedProtocolIsTheRecording(t *testing.T) {
	var embedded map[string]any
	if err := json.Unmarshal(protocolJSON, &embedded); err != nil {
		t.Fatal(err)
	}
	for list, exchangeName := range map[string]string{"tools": "tools-list", "prompts": "prompts-list", "resources": "resources-list"} {
		want := at(t, loadExchange(t, exchangeName).responseJSON(t), "result", list)
		if d := diffJSON(list, want, embedded[list]); d != nil {
			t.Errorf("protocol.json differs from the recorded %s:\n%s", exchangeName, strings.Join(d, "\n"))
		}
	}
	if len(embedded) != 3 {
		t.Errorf("protocol.json has %d members, want tools, prompts and resources", len(embedded))
	}
}

func TestLoadProtocolRefusesWhatItCannotServe(t *testing.T) {
	// Text replacements on the real file: each must make loading fail.
	breakages := map[string][2]string{
		"an unknown tool member":          {`"title": "Find Station",`, `"title": "Find Station", "icons": [],`},
		"a task-capable tool":             {`"taskSupport": "forbidden"`, `"taskSupport": "optional"`},
		"an unsupported schema keyword":   {`"maxLength": 100,`, `"maxLength": 100, "pattern": "^a",`},
		"an unsupported property type":    {`"type": "boolean",`, `"type": "integer",`},
		"a tool without unavailable text": {`"name": "find_station",`, `"name": "find_stations",`},
		"a prompt without a text":         {`"name": "check_service_alerts",`, `"name": "check_alerts",`},
	}
	for what, change := range breakages {
		if !strings.Contains(string(protocolJSON), change[0]) {
			t.Fatalf("%s: protocol.json no longer contains %s", what, change[0])
		}
		broken := strings.Replace(string(protocolJSON), change[0], change[1], 1)
		if _, err := loadProtocol([]byte(broken)); err == nil {
			t.Errorf("%s: loaded without error", what)
		}
	}
	if _, err := loadProtocol(protocolJSON); err != nil {
		t.Errorf("the real file: %v", err)
	}
}

// ---- protocol versions ----

func initializeBody(version string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + version + `","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
}

// Each protocol version before 2026-07-28 keeps working the way an existing
// client uses it: initialize, the initialized notification, then requests.
func TestOlderProtocolVersions(t *testing.T) {
	for _, version := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"} {
		for _, withHeader := range []bool{true, false} {
			// Clients send MCP-Protocol-Version from 2025-06-18 on; the older
			// ones do not know the header.
			t.Run(fmt.Sprintf("%s/header=%v", version, withHeader), func(t *testing.T) {
				ts := newTestServer(t)
				var extra []string
				if withHeader {
					extra = []string{"MCP-Protocol-Version", version}
				}

				resp := ts.post(t, initializeBody(version))
				body := resp.JSON(t)
				if resp.Status != 200 || at(t, body, "result", "protocolVersion") != version {
					t.Fatalf("initialize: %d %s", resp.Status, resp.Body)
				}
				if at(t, body, "result", "serverInfo", "name") != ServerName || at(t, body, "result", "serverInfo", "version") != Version {
					t.Errorf("serverInfo: %s", resp.Body)
				}
				if _, has := at(t, body, "result").(map[string]any)["instructions"]; has {
					t.Errorf("initialize result has instructions; the reference server sent none")
				}
				if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
					t.Errorf("session id %q issued", id)
				}

				if resp := ts.post(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, extra...); resp.Status != 202 || len(resp.Body) != 0 {
					t.Errorf("initialized notification: %d %q", resp.Status, resp.Body)
				}
				if resp := ts.post(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, extra...); resp.Status != 200 || len(at(t, resp.JSON(t), "result", "tools").([]any)) != 8 {
					t.Errorf("tools/list: %d %s", resp.Status, truncate(string(resp.Body), 200))
				}
				resp = ts.post(t, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"service_status","arguments":{"line":"L"}}}`, extra...)
				if resp.Status != 200 || at(t, resp.JSON(t), "result", "structuredContent", "status") != "success" {
					t.Errorf("tools/call: %d %s", resp.Status, resp.Body)
				}
				resp = ts.post(t, `{"jsonrpc":"2.0","id":4,"method":"prompts/get","params":{"name":"check_service_alerts","arguments":{"line":"7"}}}`, extra...)
				if resp.Status != 200 || at(t, resp.JSON(t), "result", "messages", 0, "content", "text") != "Are there any service alerts for the 7 train?" {
					t.Errorf("prompts/get: %d %s", resp.Status, resp.Body)
				}
				resp = ts.post(t, `{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"subway://lines"}}`, extra...)
				if resp.Status != 200 || at(t, resp.JSON(t), "result", "contents", 0, "text") != linesText {
					t.Errorf("resources/read: %d %s", resp.Status, resp.Body)
				}
				if resp := ts.post(t, `{"jsonrpc":"2.0","id":6,"method":"ping"}`, extra...); resp.Status != 200 || string(resp.Body) != `{"jsonrpc":"2.0","id":6,"result":{}}` {
					t.Errorf("ping: %d %s", resp.Status, resp.Body)
				}
			})
		}
	}
}

// A client that connected to version 1.x keeps the session id it was given and
// sends it with every request. Its requests are served as they are: no "session
// not found", no new initialize needed.
func TestClientWithASessionFromTheOldServer(t *testing.T) {
	ts := newTestServer(t)
	session := []string{"Mcp-Session-Id", "f792f443-e90b-4945-bde0-7100de316fe8", "MCP-Protocol-Version", "2025-06-18"}

	resp := ts.post(t, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"service_status"}}`, session...)
	if resp.Status != 200 || at(t, resp.JSON(t), "result", "structuredContent", "status") != "success" {
		t.Fatalf("tools/call with an old session id: %d %s", resp.Status, resp.Body)
	}
	if got := ts.lastEvent(t)["sessionId"]; got != "f792f443" {
		t.Errorf("logged sessionId %v, want the first 8 characters the client sent", got)
	}
	if resp := ts.post(t, `{"jsonrpc":"2.0","id":8,"method":"tools/list"}`, session...); resp.Status != 200 {
		t.Errorf("tools/list with an old session id: %d", resp.Status)
	}
	// Its event stream and its goodbye get the answers the clients expect of
	// a server without sessions.
	for _, method := range []string{"GET", "DELETE"} {
		resp := ts.do(t, httpRequest{Method: method, Path: "/mcp", Headers: map[string]string{"Mcp-Session-Id": session[1], "Accept": "text/event-stream"}})
		if resp.Status != 405 || resp.Header.Get("Allow") != "POST" {
			t.Errorf("%s /mcp: %d, Allow %q; want 405 and POST", method, resp.Status, resp.Header.Get("Allow"))
		}
	}
}

// A request needs no initialize first, with or without a declared version.
func TestToolCallWithoutInitialize(t *testing.T) {
	for _, headers := range [][]string{nil, {"MCP-Protocol-Version", "2025-06-18"}, {"MCP-Protocol-Version", "2024-11-05"}} {
		ts := newTestServer(t)
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find_station","arguments":{"query":"canal"}}}`, headers...)
		if resp.Status != 200 || at(t, resp.JSON(t), "result", "content", 0, "text") != okText {
			t.Errorf("headers %v: %d %s", headers, resp.Status, resp.Body)
		}
		if calls := ts.tools.Calls(); len(calls) != 1 || calls[0] != (toolCall{"find_station", `{"query":"canal"}`}) {
			t.Errorf("headers %v: tool calls %v", headers, calls)
		}
	}
}

// ---- the 2026-07-28 revision ----

const newProtocolMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}`

func newProtocolHeaders(method, name string) []string {
	h := []string{"MCP-Protocol-Version", "2026-07-28", "Mcp-Method", method}
	if name != "" {
		h = append(h, "Mcp-Name", name)
	}
	return h
}

func TestNewProtocolRevision(t *testing.T) {
	ts := newTestServer(t)

	t.Run("tools/call", func(t *testing.T) {
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_status","arguments":{"line":"L"},`+newProtocolMeta+`}}`,
			newProtocolHeaders("tools/call", "service_status")...)
		body := resp.JSON(t)
		if resp.Status != 200 || at(t, body, "result", "structuredContent", "status") != "success" || at(t, body, "result", "resultType") != "complete" {
			t.Errorf("%d %s", resp.Status, resp.Body)
		}
	})
	t.Run("invalid arguments are a tool result", func(t *testing.T) {
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nearest_station","arguments":{"lat":400,"lon":-74},`+newProtocolMeta+`}}`,
			newProtocolHeaders("tools/call", "nearest_station")...)
		if resp.Status != 200 || at(t, resp.JSON(t), "result", "isError") != true {
			t.Errorf("%d %s", resp.Status, resp.Body)
		}
	})
	t.Run("unknown tool is a tool result", func(t *testing.T) {
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"no_such_tool","arguments":{},`+newProtocolMeta+`}}`,
			newProtocolHeaders("tools/call", "no_such_tool")...)
		if resp.Status != 200 || at(t, resp.JSON(t), "result", "content", 0, "text") != "MCP error -32602: Tool no_such_tool not found" {
			t.Errorf("%d %s", resp.Status, resp.Body)
		}
	})
	t.Run("prompts/get and resources/read", func(t *testing.T) {
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"check_elevator_status","arguments":{"station":"Canal St"},`+newProtocolMeta+`}}`,
			newProtocolHeaders("prompts/get", "check_elevator_status")...)
		if resp.Status != 200 || at(t, resp.JSON(t), "result", "messages", 0, "content", "text") != "Are the elevators working at Canal St?" {
			t.Errorf("prompts/get: %d %s", resp.Status, resp.Body)
		}
		resp = ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"subway://major-stations",`+newProtocolMeta+`}}`,
			newProtocolHeaders("resources/read", "subway://major-stations")...)
		if resp.Status != 200 || at(t, resp.JSON(t), "result", "contents", 0, "text") != majorStationsText {
			t.Errorf("resources/read: %d %s", resp.Status, resp.Body)
		}
	})
	// The SDK maps protocol errors to HTTP statuses for this revision
	// (streamable.go:1197-1223) and answers them in JSON itself.
	t.Run("unknown method is 404 with a JSON-RPC error", func(t *testing.T) {
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"does/not/exist","params":{`+newProtocolMeta+`}}`, newProtocolHeaders("does/not/exist", "")...)
		if resp.Status != 404 || at(t, resp.JSON(t), "error", "code") != float64(-32601) || at(t, resp.JSON(t), "id") != float64(1) {
			t.Errorf("%d %s", resp.Status, resp.Body)
		}
	})
	t.Run("a header that contradicts the body is 400", func(t *testing.T) {
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{`+newProtocolMeta+`}}`, newProtocolHeaders("tools/call", "")...)
		if resp.Status != 400 || at(t, resp.JSON(t), "error", "code") != float64(-32020) {
			t.Errorf("%d %s", resp.Status, resp.Body)
		}
	})
	t.Run("initialize is gone", func(t *testing.T) {
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28","capabilities":{},"clientInfo":{"name":"t","version":"1"},`+newProtocolMeta+`}}`,
			newProtocolHeaders("initialize", "")...)
		if resp.Status != 404 || at(t, resp.JSON(t), "error", "code") != float64(-32601) {
			t.Errorf("%d %s", resp.Status, resp.Body)
		}
	})
	t.Run("a version from the future is refused with the supported ones", func(t *testing.T) {
		meta := strings.Replace(newProtocolMeta, "2026-07-28", "2027-01-01", 1)
		resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{`+meta+`}}`, "MCP-Protocol-Version", "2027-01-01", "Mcp-Method", "tools/list")
		body := resp.JSON(t)
		if resp.Status != 400 || at(t, body, "error", "code") != float64(-32022) || len(at(t, body, "error", "data", "supported").([]any)) != 5 {
			t.Errorf("%d %s", resp.Status, resp.Body)
		}
	})
}

// server/discover belongs to 2026-07-28. An older client that probes for it
// gets "method not found" and falls back to initialize.
func TestServerDiscoverFromAnOlderClient(t *testing.T) {
	ts := newTestServer(t)
	resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`)
	if resp.Status != 200 || at(t, resp.JSON(t), "error", "code") != float64(-32601) {
		t.Errorf("%d %s", resp.Status, resp.Body)
	}
}

// subscriptions/listen (2026-07-28) is the one request answered with an event
// stream, and one a client would keep open for as long as it wants to hear
// about list changes. The server announces none (the lists never change), so
// a listen is acknowledged with nothing granted and ends at once. The stream
// reaches the client as it is written.
func TestSubscriptionsListenEndsAtOnce(t *testing.T) {
	ts := newTestServer(t)
	body := `{"jsonrpc":"2.0","id":7,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true,"promptsListChanged":true,"resourcesListChanged":true},` + newProtocolMeta + `}}`
	req, err := http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range jsonHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "subscriptions/listen")
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d, Content-Type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	// The server ends the stream itself: reading to its end must not hang.
	type read struct {
		events []string
		err    error
	}
	done := make(chan read, 1)
	go func() {
		var r read
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if data, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
				r.events = append(r.events, data)
			}
		}
		r.err = scanner.Err()
		done <- r
	}()
	var got read
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the listen stream is still open after 5s")
	}
	if got.err != nil || len(got.events) != 2 {
		t.Fatalf("stream: %v, events %q", got.err, got.events)
	}
	// First the acknowledgement, granting nothing; then the result.
	ack := mustJSON(t, got.events[0])
	if at(t, ack, "method") != "notifications/subscriptions/acknowledged" {
		t.Errorf("first event: %s", got.events[0])
	}
	if granted := at(t, ack, "params", "notifications"); len(granted.(map[string]any)) != 0 {
		t.Errorf("subscriptions granted: %v", granted)
	}
	if result := mustJSON(t, got.events[1]); at(t, result, "id") != float64(7) || at(t, result, "result") == nil {
		t.Errorf("second event: %s", got.events[1])
	}

	deadline := time.Now().Add(5 * time.Second)
	for ts.eventCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if event := ts.lastEvent(t); event["statusCode"] != float64(200) || event["mcpMethod"] != "subscriptions/listen" || event["success"] != true {
		t.Errorf("event: %v", event)
	}
}

// What the server says it can do: tools, prompts and resources, each without
// listChanged or subscriptions, and nothing else. To a client of any version.
func TestCapabilitiesAnnounceNoListChanges(t *testing.T) {
	ts := newTestServer(t)
	want := mustJSON(t, noListChanges)
	for _, version := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"} {
		resp := ts.post(t, initializeBody(version))
		if d := diffJSON("", want, at(t, resp.JSON(t), "result", "capabilities")); d != nil {
			t.Errorf("initialize %s capabilities: %s", version, resp.Body)
		}
	}
	resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{`+newProtocolMeta+`}}`, newProtocolHeaders("server/discover", "")...)
	if d := diffJSON("", want, at(t, resp.JSON(t), "result", "capabilities")); d != nil {
		t.Errorf("server/discover capabilities: %s", resp.Body)
	}
	// On the wire: three empty objects.
	if !strings.Contains(string(resp.Body), `"capabilities":{"prompts":{},"resources":{},"tools":{}}`) {
		t.Errorf("capabilities as sent: %s", resp.Body)
	}
}

// The SDK refuses requests that arrive on a loopback address with a foreign
// Host header (DNS rebinding, streamable.go:363-372). That stays on: it
// protects a server run on a developer's machine, and does not concern Railway,
// whose proxy reaches the container on its network address.
func TestLoopbackRequestsWithAForeignHostAreRefused(t *testing.T) {
	ts := newTestServer(t)
	req, err := http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range jsonHeaders {
		req.Header.Set(k, v)
	}
	req.Host = "attacker.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("answer is not JSON: %v", err)
	}
	if resp.StatusCode != 403 || at(t, body, "error", "code") != float64(-32000) {
		t.Errorf("%d %v", resp.StatusCode, body)
	}
	// The same request to the same listener under its own name is served.
	if resp := ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); resp.Status != 200 {
		t.Errorf("ping: %d", resp.Status)
	}
}

func TestParseJSONMatchesReference(t *testing.T) {
	var golden struct {
		Stringify []struct {
			JSON string `json:"json"`
			Out  string `json:"out"`
		} `json:"stringify"`
	}
	readGolden(t, "logging.json", &golden)
	if len(golden.Stringify) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range golden.Stringify {
		v, err := parseJSON([]byte(c.JSON))
		if err != nil {
			t.Errorf("parseJSON(%s): %v", c.JSON, err)
			continue
		}
		if got := string(valJSON(v)); got != c.Out {
			t.Errorf("valJSON(parseJSON(%s)):\n got %s\nwant %s", c.JSON, got, c.Out)
		}
	}
	for _, bad := range []string{``, `{`, `{"a":1}x`, `[1,]`, `{"a"}`, strings.Repeat("[", 300) + strings.Repeat("]", 300)} {
		if _, err := parseJSON([]byte(bad)); err == nil {
			t.Errorf("parseJSON(%s): no error", truncate(bad, 40))
		}
	}
	// What only objects have, and the conversions the log lines use.
	obj := compat.NewObject().Set("a", []any{"x", nil, 1.5})
	if valGet(obj, "b") != undefined || valGet("text", "length") != undefined || valGet(nil, "a") != undefined {
		t.Error("valGet: a missing property is not undefined")
	}
	if got := valString(valGet(obj, "a")); got != "x,,1.5" {
		t.Errorf("valString(array): %q", got)
	}
}
