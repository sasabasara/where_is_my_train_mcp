package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"whereismytrain/internal/jsx"
	"whereismytrain/internal/tools"
)

// unavailableText is what a tool answers (flagged isError) when its handler
// fails: the same generic sentence per tool as the TypeScript server.
var unavailableText = map[string]string{
	"find_station":                  "Station search temporarily unavailable. Please try again later.",
	"next_trains":                   "Train arrival data temporarily unavailable. Please try again later.",
	"service_status":                "Service status temporarily unavailable. Please try again later.",
	"subway_alerts":                 "Subway alerts temporarily unavailable. Please try again later.",
	"station_transfers":             "Station transfer data temporarily unavailable. Please try again later.",
	"nearest_station":               "Nearest station search temporarily unavailable. Please try again later.",
	"service_disruptions":           "Service disruption data temporarily unavailable. Please try again later.",
	"elevator_and_escalator_status": "Elevator and escalator status temporarily unavailable. Please try again later.",
}

// maxLoggedError bounds the error text written to the log.
const maxLoggedError = 500

// toolError is a tool result flagged isError with one text item.
func toolError(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
		IsError: true,
	}
}

// toolHandler serves tools/call for one tool: validate the arguments against
// the published input schema, run the tool, and shape the result as the
// TypeScript server did (wrapHandlerResult in src/index.ts).
func (a *app) toolHandler(def *toolDef) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// "arguments" may be left out (it then counts as {}), but when present
		// it must be an object. The TypeScript SDK refused anything else with a
		// protocol error, before the tool was looked at.
		args := jsx.NewObject()
		if raw := req.Params.Arguments; len(raw) > 0 {
			parsed, err := parseJS(raw)
			obj, ok := parsed.(*jsx.Object)
			if err != nil || !ok {
				return nil, &jsonrpc.Error{
					Code:    jsonrpc.CodeInvalidParams,
					Message: "Invalid params: arguments must be an object",
				}
			}
			args = obj
		}

		accepted, issues := def.input.validate(args)
		if issues != nil {
			return toolError("MCP error -32602: Input validation error: Invalid arguments for tool " + def.Name + ": " + issues.text()), nil
		}

		a.logToolCall(def.Name, accepted)
		result, err := a.callTool(ctx, def.Name, jsStringify(accepted))
		if err != nil {
			// The TypeScript server logged only "[Tool] <name> error" and threw
			// the reason away. The reason is logged here; the arguments never
			// are. (A tool must not put rider coordinates into its errors.)
			a.d.Env.Log.ErrLine("[Tool] " + def.Name + " error: " + truncate(err.Error(), maxLoggedError))
			return toolError(unavailableText[def.Name]), nil
		}
		a.logToolResult(def.Name, result.Text)

		out := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: result.Text}},
			IsError: result.IsError,
		}
		// The handler's text is JSON; clients that read structuredContent get
		// the same JSON, parsed. The bytes are passed through, not re-encoded.
		structured := false
		if result.Text != "" && json.Valid([]byte(result.Text)) {
			out.StructuredContent = json.RawMessage(result.Text)
			structured = jsonTextTruthy(result.Text)
		}
		// Every tool declares an output schema. As in the TypeScript server, a
		// result that is not flagged as an error must carry structured content
		// that matches it; otherwise the call fails with one of these answers.
		if !result.IsError {
			if !structured {
				return toolError("MCP error -32602: Output validation error: Tool " + def.Name + " has an output schema but no structured content was provided"), nil
			}
			if err := def.checkOutput(result.Text); err != nil {
				// The reason is for the log only: it quotes the result. Not
				// even there for nearest_station, whose results are tied to
				// the rider's position.
				reason := ""
				if def.Name != "nearest_station" {
					reason = ": " + truncate(strings.Join(strings.Fields(err.Error()), " "), maxLoggedError)
				}
				a.d.Env.Log.ErrLine("[Tool] " + def.Name + " error: result does not match the output schema" + reason)
				return toolError("MCP error -32602: Output validation error: Invalid structured content for tool " + def.Name), nil
			}
		}
		return out, nil
	}
}

// callTool runs the tool and turns a panic into an error, so that one broken
// call cannot take the server down (the SDK runs handlers on its own
// goroutines and does not recover).
func (a *app) callTool(ctx context.Context, name string, args json.RawMessage) (result tools.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	if a.d.Tools == nil {
		return tools.Result{}, fmt.Errorf("no tool implementation configured")
	}
	return a.d.Tools.Call(ctx, name, args)
}

// jsonTextTruthy reports whether valid JSON text parses to a value JavaScript
// treats as true: everything but null, false, 0 and "".
func jsonTextTruthy(text string) bool {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	if trimmed == "" {
		return false
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return true
	}
	v, err := parseJS([]byte(text))
	return err == nil && jsTruthy(v)
}

// logToolCall writes "[Tool] <name> called: { key: value, ... }" for the
// accepted arguments, with GPS coordinates left out.
func (a *app) logToolCall(name string, args *jsx.Object) {
	var parts []string
	if safe := redactToolArgs(name, args); safe != nil {
		for _, k := range safe.Keys() {
			v, _ := safe.Get(k)
			parts = append(parts, k+": "+string(jsStringify(v)))
		}
	}
	a.d.Env.Log.Line("[Tool] " + name + " called: { " + strings.Join(parts, ", ") + " }")
}

// logToolResult writes "[Tool] <name> completed: <summary>", the summary
// chosen from the handler's JSON by the same rules, in the same order, as the
// TypeScript logToolResult.
func (a *app) logToolResult(name, text string) {
	if text == "" {
		a.d.Env.Log.Line("[Tool] " + name + " completed: empty response")
		return
	}
	summary, ok := resultSummary(text)
	if !ok {
		a.d.Env.Log.Line("[Tool] " + name + " completed")
		return
	}
	a.d.Env.Log.Line("[Tool] " + name + " completed: " + summary)
}

// resultSummary reports false where the TypeScript code threw (text that is
// not JSON, or a property read from null or undefined).
func resultSummary(text string) (string, bool) {
	parsed, err := parseJS([]byte(text))
	if err != nil || parsed == nil {
		return "", false // JSON.parse failed, or null.data
	}
	data := jsGet(parsed, "data")
	// length reads x.length, which throws when x is null or undefined.
	length := func(x any) (string, bool) {
		if jsNullish(x) {
			return "", false
		}
		return jsString(jsLength(x)), true
	}
	if jsGet(parsed, "status") == "error" {
		return "error: " + jsString(jsGet(parsed, "message")), true
	}
	if arr, isArray := data.([]any); isArray {
		return fmt.Sprintf("%d result(s)", len(arr)), true
	}
	if jsTruthy(jsGet(data, "ambiguous")) {
		n, ok := length(jsGet(data, "options"))
		return "ambiguous: " + n + " station(s)", ok
	}
	if v := jsGet(data, "stations"); jsTruthy(v) {
		n, ok := length(v)
		return n + " station(s)", ok
	}
	if v := jsGet(data, "arrivals"); jsTruthy(v) {
		n, ok := length(v)
		return n + " arrival(s)", ok
	}
	if jsTruthy(jsGet(data, "alerts")) {
		return jsString(jsGet(data, "total")) + " alert(s)", true
	}
	if v := jsGet(data, "disruptions"); jsTruthy(v) {
		n, ok := length(v)
		return jsString(jsGet(data, "systemStatus")) + ", " + n + " disruption(s)", ok
	}
	if jsTruthy(jsGet(data, "outages")) {
		return jsString(jsGet(data, "total")) + " outage(s)", true
	}
	if jsTruthy(jsGet(data, "connections")) {
		n, ok := length(jsGet(data, "lines"))
		return n + " line(s)", ok
	}
	if v := jsGet(data, "activeTrips"); v != jsUndefined {
		return jsString(v) + " trip(s), " + jsString(jsGet(data, "activeAlerts")) + " alert(s)", true
	}
	return "ok", true
}

// redactToolArgs keeps rider GPS coordinates out of the logs: a copy of args
// without lat and lon for nearest_station. Anything but an object gives nil
// (logged as null). tool is the request's params.name, of any JSON type.
func redactToolArgs(tool any, args any) *jsx.Object {
	obj, ok := args.(*jsx.Object)
	if !ok || obj == nil {
		return nil
	}
	safe := jsx.NewObject()
	for _, k := range obj.Keys() {
		v, _ := obj.Get(k)
		safe.Set(k, v)
	}
	if tool == "nearest_station" {
		safe.Delete("lat")
		safe.Delete("lon")
	}
	return safe
}

// truncate cuts s to at most max bytes, on a character boundary.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut]
}
