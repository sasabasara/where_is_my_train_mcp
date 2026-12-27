// Package tools implements the MCP tools and the text of the MCP resources.
package tools

import (
	"context"
	"encoding/json"
)

// Result is what a tool handler returns: the compact JSON text that becomes
// content[0].text, and whether the MCP result is flagged isError.
type Result struct {
	Text    string
	IsError bool
}

// Caller runs one tool by name with its raw JSON arguments. A returned error
// makes the server answer with the tool's generic "temporarily unavailable"
// text.
type Caller interface {
	Call(ctx context.Context, name string, args json.RawMessage) (Result, error)
}
