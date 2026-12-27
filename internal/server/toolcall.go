package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"whereismytrain/internal/compat"
	"whereismytrain/internal/tools"
)

// unavailableText is what a tool answers (flagged isError) when its handler
// fails: one generic sentence per tool.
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
// the published input schema, run the tool, and turn its answer into an MCP
// result.
func (a *app) toolHandler(def *toolDef) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// "arguments" may be left out (it then counts as {}), but when present
		// it must be an object. Anything else is a protocol error, before the
		// tool is looked at.
		args := compat.NewObject()
		if raw := req.Params.Arguments; len(raw) > 0 {
			parsed, err := parseJSON(raw)
			obj, ok := parsed.(*compat.Object)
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
		result, err := a.callTool(ctx, def.Name, valJSON(accepted))
		if err != nil {
			// The reason is logged; the arguments never are. (A tool must not put
			// rider coordinates into its errors.)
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
		// Every tool declares an output schema. A result that is not flagged as
		// an error must carry structured content that matches it; otherwise the
		// call fails with one of these answers.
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

// jsonTextTruthy reports whether valid JSON text is anything but null, false, 0
// and "".
func jsonTextTruthy(text string) bool {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	if trimmed == "" {
		return false
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return true
	}
	v, err := parseJSON([]byte(text))
	return err == nil && valTruthy(v)
}

// logToolCall writes "[Tool] <name> called: { key: value, ... }" for the
// accepted arguments, with GPS coordinates left out.
func (a *app) logToolCall(name string, args *compat.Object) {
	var parts []string
	if safe := redactToolArgs(name, args); safe != nil {
		for _, k := range safe.Keys() {
			v, _ := safe.Get(k)
			parts = append(parts, k+": "+string(valJSON(v)))
		}
	}
	a.d.Env.Log.Line("[Tool] " + name + " called: { " + strings.Join(parts, ", ") + " }")
}

// logToolResult writes "[Tool] <name> completed: <summary>", the summary
// chosen from the handler's JSON (see resultSummary).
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

// resultSummary reports false when there is nothing to summarize: text that is
// not JSON or is null, or a list that is missing or null.
func resultSummary(text string) (string, bool) {
	parsed, err := parseJSON([]byte(text))
	if err != nil || parsed == nil {
		return "", false // not JSON, or null
	}
	data := valGet(parsed, "data")
	// length is the length of x as text; it fails when x is null or missing.
	length := func(x any) (string, bool) {
		if valNullish(x) {
			return "", false
		}
		return valString(valLength(x)), true
	}
	if valGet(parsed, "status") == "error" {
		return "error: " + valString(valGet(parsed, "message")), true
	}
	if arr, isArray := data.([]any); isArray {
		return fmt.Sprintf("%d result(s)", len(arr)), true
	}
	if valTruthy(valGet(data, "ambiguous")) {
		n, ok := length(valGet(data, "options"))
		return "ambiguous: " + n + " station(s)", ok
	}
	if v := valGet(data, "stations"); valTruthy(v) {
		n, ok := length(v)
		return n + " station(s)", ok
	}
	if v := valGet(data, "arrivals"); valTruthy(v) {
		n, ok := length(v)
		return n + " arrival(s)", ok
	}
	if valTruthy(valGet(data, "alerts")) {
		return valString(valGet(data, "total")) + " alert(s)", true
	}
	if v := valGet(data, "disruptions"); valTruthy(v) {
		n, ok := length(v)
		return valString(valGet(data, "systemStatus")) + ", " + n + " disruption(s)", ok
	}
	if valTruthy(valGet(data, "outages")) {
		return valString(valGet(data, "total")) + " outage(s)", true
	}
	if valTruthy(valGet(data, "connections")) {
		n, ok := length(valGet(data, "lines"))
		return n + " line(s)", ok
	}
	if v := valGet(data, "activeTrips"); v != undefined {
		return valString(v) + " trip(s), " + valString(valGet(data, "activeAlerts")) + " alert(s)", true
	}
	return "ok", true
}

// redactToolArgs keeps rider GPS coordinates out of the logs: a copy of args
// without lat and lon for nearest_station. Anything but an object gives nil
// (logged as null). tool is the request's params.name, of any JSON type.
func redactToolArgs(tool any, args any) *compat.Object {
	obj, ok := args.(*compat.Object)
	if !ok || obj == nil {
		return nil
	}
	safe := compat.NewObject()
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
