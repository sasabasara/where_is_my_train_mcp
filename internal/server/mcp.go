package server

import (
	"context"
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// promptTexts builds each prompt's single user message from its arguments.
var promptTexts = map[string]func(args map[string]string) string{
	"check_train_arrivals": func(args map[string]string) string {
		return "What are the next trains arriving at " + args["station"] + "?"
	},
	"check_service_alerts": func(args map[string]string) string {
		if line := args["line"]; line != "" {
			return "Are there any service alerts for the " + line + " train?"
		}
		return "Are there any subway service alerts right now?"
	},
	"check_elevator_status": func(args map[string]string) string {
		return "Are the elevators working at " + args["station"] + "?"
	},
}

// newMCPServer registers the tools, prompts and resources of protocol.json on
// an SDK server.
func (a *app) newMCPServer() *mcp.Server {
	server := mcp.NewServer(
		&mcp.Implementation{Name: ServerName, Version: Version},
		&mcp.ServerOptions{
			// Tools, prompts and resources, and nothing else: no "logging" (the
			// SDK's default, which the TypeScript server did not have), and no
			// listChanged. The TypeScript server announced listChanged, but the
			// lists never change, and announcing it makes a 2026-07-28 client
			// hold a subscriptions/listen stream open for nothing.
			Capabilities: &mcp.ServerCapabilities{
				Tools:     &mcp.ToolCapabilities{},
				Prompts:   &mcp.PromptCapabilities{},
				Resources: &mcp.ResourceCapabilities{},
			},
			Logger: newSDKLogger(a.d.Env.Log),
		},
	)
	server.AddReceivingMiddleware(a.recoverMiddleware, a.compatMiddleware)

	for _, def := range protocol.Tools {
		server.AddTool(&mcp.Tool{
			Name:         def.Name,
			Title:        def.Title,
			Description:  def.Description,
			InputSchema:  def.InputSchema,
			OutputSchema: def.OutputSchema,
			Annotations: &mcp.ToolAnnotations{
				ReadOnlyHint:    *def.Annotations.ReadOnlyHint,
				DestructiveHint: def.Annotations.DestructiveHint,
				IdempotentHint:  *def.Annotations.IdempotentHint,
				OpenWorldHint:   def.Annotations.OpenWorldHint,
			},
		}, a.toolHandler(def))
	}

	for _, def := range protocol.Prompts {
		prompt := &mcp.Prompt{Name: def.Name, Description: def.Description}
		for _, arg := range def.Arguments {
			prompt.Arguments = append(prompt.Arguments, &mcp.PromptArgument{
				Name: arg.Name, Description: arg.Description, Required: arg.Required,
			})
		}
		text := promptTexts[def.Name]
		server.AddPrompt(prompt, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{
				Role:    "user",
				Content: &mcp.TextContent{Text: text(req.Params.Arguments)},
			}}}, nil
		})
	}

	for _, def := range protocol.Resources {
		var body func(context.Context) (string, error)
		switch def.URI {
		case "subway://lines":
			body = a.d.LinesJSON
		case "subway://major-stations":
			body = a.d.MajorStationsJSON
		default:
			panic(fmt.Sprintf("protocol.json: no source for resource %q", def.URI))
		}
		server.AddResource(&mcp.Resource{
			URI:         def.URI,
			Name:        def.Name,
			Description: def.Description,
			MIMEType:    def.MIMEType,
		}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			if body == nil {
				return nil, fmt.Errorf("resource %s is not available", def.URI)
			}
			text, err := body(ctx)
			if err != nil {
				a.d.Env.Log.ErrLine("[Resource] " + def.URI + " error: " + truncate(err.Error(), maxLoggedError))
				return nil, err
			}
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: def.MIMEType,
				Text:     text,
			}}}, nil
		})
	}
	return server
}

// recoverMiddleware turns a panic in any MCP handler into a JSON-RPC internal
// error. The SDK runs handlers on its own goroutines and does not recover, so
// a panic there would otherwise end the process.
func (a *app) recoverMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (result mcp.Result, err error) {
		defer func() {
			if r := recover(); r != nil {
				a.d.Env.Log.ErrLine("[MCP] " + truncate(method, 100) + " panic: " + truncate(fmt.Sprint(r), maxLoggedError))
				result, err = nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "Internal error"}
			}
		}()
		return next(ctx, method, req)
	}
}

// compatMiddleware keeps two things the way the TypeScript server had them,
// where the Go SDK on its own differs:
//
//   - a call to a tool that does not exist is answered with a tool result
//     flagged isError (the SDK answers with a JSON-RPC error), which the model
//     gets to read; a call that names no tool at all is a JSON-RPC error;
//   - tools and prompts are listed in the order they were registered (the SDK
//     sorts them by name).
func (a *app) compatMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	toolOrder := map[string]int{}
	for i, def := range protocol.Tools {
		toolOrder[def.Name] = i
	}
	promptOrder := map[string]int{}
	for i, def := range protocol.Prompts {
		promptOrder[def.Name] = i
	}
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if call, ok := req.(*mcp.CallToolRequest); ok && method == "tools/call" && call.Params != nil {
			if call.Params.Name == "" {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Invalid params: missing tool name"}
			}
			if _, known := toolOrder[call.Params.Name]; !known {
				return toolError("MCP error -32602: Tool " + printableToolName(call.Params.Name) + "not found"), nil
			}
		}
		result, err := next(ctx, method, req)
		if err != nil {
			return result, err
		}
		switch res := result.(type) {
		case *mcp.ListToolsResult:
			if res != nil {
				slices.SortStableFunc(res.Tools, func(x, y *mcp.Tool) int { return toolOrder[x.Name] - toolOrder[y.Name] })
			}
		case *mcp.ListPromptsResult:
			if res != nil {
				slices.SortStableFunc(res.Prompts, func(x, y *mcp.Prompt) int { return promptOrder[x.Name] - promptOrder[y.Name] })
			}
		}
		return result, err
	}
}

// printableToolName is the name followed by a space when it could be a tool
// name (letters, digits, "_", "-", ".", at most 64 of them), and empty
// otherwise: the answer does not repeat arbitrary input.
func printableToolName(name string) string {
	if name == "" || len(name) > 64 {
		return ""
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.'
		if !ok {
			return ""
		}
	}
	return name + " "
}
