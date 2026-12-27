package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A real MCP client (the Go SDK's own) talks to the server over HTTP, once per
// protocol generation: the handshake of each older version, and the
// sessionless 2026-07-28 revision.
func TestRealClientInterop(t *testing.T) {
	for _, version := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25", "2026-07-28"} {
		t.Run(version, func(t *testing.T) {
			ts := newTestServer(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			client := mcp.NewClient(&mcp.Implementation{Name: "interop-test", Version: "1"}, nil)
			session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp"}, &mcp.ClientSessionOptions{ProtocolVersion: version})
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			defer session.Close()

			init := session.InitializeResult()
			if init == nil || init.Capabilities == nil || init.Capabilities.Tools == nil || init.Capabilities.Prompts == nil || init.Capabilities.Resources == nil || init.Capabilities.Logging != nil {
				t.Fatalf("capabilities: %+v", init)
			}
			if caps := init.Capabilities; caps.Tools.ListChanged || caps.Prompts.ListChanged || caps.Resources.ListChanged || caps.Resources.Subscribe {
				t.Errorf("list changes or subscriptions announced: %+v %+v %+v", caps.Tools, caps.Prompts, caps.Resources)
			}

			listed, err := session.ListTools(ctx, nil)
			if err != nil || len(listed.Tools) != 8 || listed.Tools[0].Name != "find_station" || listed.Tools[7].Name != "elevator_and_escalator_status" {
				t.Fatalf("tools/list: %v, %d tools", err, len(listed.Tools))
			}
			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "next_trains", Arguments: map[string]any{"station": "times sq", "limit": 2}})
			if err != nil || result.IsError || len(result.Content) != 1 || result.Content[0].(*mcp.TextContent).Text != okText {
				t.Fatalf("tools/call: %v %+v", err, result)
			}
			structured, _ := json.Marshal(result.StructuredContent)
			if d := diffJSON("", mustJSON(t, okText), mustJSON(t, string(structured))); d != nil {
				t.Errorf("structuredContent: %s", structured)
			}
			if calls := ts.tools.Calls(); len(calls) != 1 || calls[0] != (toolCall{"next_trains", `{"station":"times sq","limit":2}`}) {
				t.Errorf("tool calls: %v", calls)
			}
			// Invalid arguments come back as a result the model can read.
			result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "nearest_station", Arguments: map[string]any{"lat": 400, "lon": -74}})
			if err != nil || !result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "less than or equal to 90 at lat") {
				t.Errorf("invalid arguments: %v %+v", err, result)
			}

			prompts, err := session.ListPrompts(ctx, nil)
			if err != nil || len(prompts.Prompts) != 3 || prompts.Prompts[0].Name != "check_train_arrivals" {
				t.Errorf("prompts/list: %v %+v", err, prompts)
			}
			prompt, err := session.GetPrompt(ctx, &mcp.GetPromptParams{Name: "check_train_arrivals", Arguments: map[string]string{"station": "Canal St"}})
			if err != nil || len(prompt.Messages) != 1 || prompt.Messages[0].Content.(*mcp.TextContent).Text != "What are the next trains arriving at Canal St?" {
				t.Errorf("prompts/get: %v %+v", err, prompt)
			}
			resources, err := session.ListResources(ctx, nil)
			if err != nil || len(resources.Resources) != 2 {
				t.Errorf("resources/list: %v %+v", err, resources)
			}
			read, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "subway://lines"})
			if err != nil || len(read.Contents) != 1 || read.Contents[0].Text != linesText || read.Contents[0].MIMEType != "application/json" {
				t.Errorf("resources/read: %v %+v", err, read)
			}
			if version < "2026-07-28" { // ping left the protocol with 2026-07-28
				if err := session.Ping(ctx, nil); err != nil {
					t.Errorf("ping: %v", err)
				}
			}
			if err := session.Close(); err != nil {
				t.Errorf("close: %v", err)
			}

			// Every request was a POST answered 200 or 202, except the older
			// client's attempt at an event stream (GET) and its goodbye
			// (DELETE, only sent with a session id, which it never got).
			for _, event := range ts.requestEvents(t) {
				status := event["statusCode"].(float64)
				switch event["method"] {
				case "POST":
					if status != 200 && status != 202 {
						t.Errorf("POST %v answered %v", event["mcpMethod"], status)
					}
				default:
					if status != 405 {
						t.Errorf("%v /mcp answered %v", event["method"], status)
					}
				}
			}
			if s := ts.stderr.String(); s != "" {
				t.Errorf("error log: %s", s)
			}
		})
	}
}

// A 2026-07-28 client that wants to hear about list changes would open a
// subscriptions/listen stream and keep it open, if the server announced
// listChanged. It does not announce it (the lists never change), so the client
// opens none.
func TestRealClientDoesNotListenForListChanges(t *testing.T) {
	ts := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	nothing := func(context.Context, *mcp.ToolListChangedRequest) {}
	client := mcp.NewClient(&mcp.Implementation{Name: "interop-test", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler:     nothing,
		PromptListChangedHandler:   func(context.Context, *mcp.PromptListChangedRequest) {},
		ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) {},
	})
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := session.ListTools(ctx, nil); err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	// Both requests are logged; a listen would have been sent between them.
	deadline := time.Now().Add(5 * time.Second)
	for ts.eventCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	var methods []string
	for _, event := range ts.requestEvents(t) {
		methods = append(methods, fmt.Sprint(event["mcpMethod"]))
	}
	if got := strings.Join(methods, ","); got != "server/discover,tools/list" {
		t.Errorf("requests made: %s", got)
	}
}

// Many clients at once: nothing is shared between requests but the rate
// limiter and the log.
func TestConcurrentRequests(t *testing.T) {
	ts := newTestServer(t)
	const clients, each = 24, 20
	var wg sync.WaitGroup
	errs := make(chan string, clients*each)
	for c := 0; c < clients; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ip := fmt.Sprintf("203.0.113.%d", c+1)
			for i := 0; i < each; i++ {
				var resp *httpResponse
				switch i % 4 {
				case 0:
					resp = ts.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nearest_station","arguments":{"lat":40.7,"lon":-74,"limit":3}}}`, "X-Real-IP", ip)
				case 1:
					resp = ts.post(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, "X-Real-IP", ip)
				case 2:
					resp = ts.post(t, `{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"subway://lines"}}`, "X-Real-IP", ip)
				case 3:
					resp = ts.post(t, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"subway_alerts","arguments":{"severity":"NOPE"}}}`, "X-Real-IP", ip)
				}
				if resp.Status != 200 || !strings.Contains(string(resp.Body), `"result"`) {
					errs <- fmt.Sprintf("client %d request %d: %d %s", c, i, resp.Status, truncate(string(resp.Body), 120))
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	// Each request is logged once (a moment after its answer, possibly).
	deadline := time.Now().Add(5 * time.Second)
	for ts.eventCount() < clients*each && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := len(ts.requestEvents(t)); got != clients*each {
		t.Errorf("%d request events, want %d", got, clients*each)
	}
	if got := len(ts.tools.Calls()); got != clients*each/4 {
		t.Errorf("%d tool calls, want %d", got, clients*each/4)
	}
}
