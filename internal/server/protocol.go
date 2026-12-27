package server

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"

	"whereismytrain/internal/jsx"
)

// protocol.json is what the TypeScript server answered to tools/list,
// prompts/list and resources/list, recorded by testdata/record-ts.mjs. It is
// the single source of the names, titles, descriptions, annotations and schemas
// that clients (and the model) see: the Go server serves it back unchanged.
//
//go:embed protocol.json
var protocolJSON []byte

type toolDef struct {
	Name         string          `json:"name"`
	Title        string          `json:"title"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	Annotations  toolAnnotations `json:"annotations"`
	Execution    json.RawMessage `json:"execution"`
	OutputSchema json.RawMessage `json:"outputSchema"`

	input  *inputSchema         // compiled InputSchema
	output *jsonschema.Resolved // OutputSchema, as the TypeScript server checked it
}

type toolAnnotations struct {
	ReadOnlyHint    *bool `json:"readOnlyHint"`
	DestructiveHint *bool `json:"destructiveHint"`
	IdempotentHint  *bool `json:"idempotentHint"`
	OpenWorldHint   *bool `json:"openWorldHint"`
}

type promptDef struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Arguments   []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Required    bool   `json:"required"`
	} `json:"arguments"`
}

type resourceDef struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MIMEType    string `json:"mimeType"`
}

type protocolDef struct {
	Tools     []*toolDef     `json:"tools"`
	Prompts   []*promptDef   `json:"prompts"`
	Resources []*resourceDef `json:"resources"`
}

// The Go SDK's Tool has no "execution" member. The TypeScript server sent
// {"taskSupport":"forbidden"}, which is also what an absent member means, so
// leaving it out changes nothing; any other value would.
const defaultExecution = `{"taskSupport":"forbidden"}`

// loadProtocol decodes the embedded file. Unknown members are an error: a
// member the Go server does not carry must not vanish silently.
func loadProtocol(data []byte) (*protocolDef, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p protocolDef
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("protocol.json: %w", err)
	}
	for _, t := range p.Tools {
		a := t.Annotations
		if t.Name == "" || t.Title == "" || t.Description == "" || len(t.OutputSchema) == 0 ||
			a.ReadOnlyHint == nil || a.DestructiveHint == nil || a.IdempotentHint == nil || a.OpenWorldHint == nil {
			return nil, fmt.Errorf("protocol.json: tool %q is incomplete", t.Name)
		}
		var err error
		if t.InputSchema, err = compactJSON(t.InputSchema); err != nil {
			return nil, fmt.Errorf("protocol.json: tool %q input schema: %w", t.Name, err)
		}
		if t.OutputSchema, err = compactJSON(t.OutputSchema); err != nil {
			return nil, fmt.Errorf("protocol.json: tool %q output schema: %w", t.Name, err)
		}
		if exec, err := compactJSON(t.Execution); err != nil || string(exec) != defaultExecution {
			return nil, fmt.Errorf("protocol.json: tool %q execution is %s, which the Go SDK cannot send", t.Name, t.Execution)
		}
		if t.input, err = compileInputSchema(t.InputSchema); err != nil {
			return nil, fmt.Errorf("protocol.json: tool %q input schema: %w", t.Name, err)
		}
		if t.output, err = compileOutputSchema(t.OutputSchema); err != nil {
			return nil, fmt.Errorf("protocol.json: tool %q output schema: %w", t.Name, err)
		}
		if _, ok := unavailableText[t.Name]; !ok {
			return nil, fmt.Errorf("protocol.json: tool %q has no \"temporarily unavailable\" text", t.Name)
		}
	}
	if len(p.Tools) != len(unavailableText) {
		return nil, fmt.Errorf("protocol.json: %d tools, %d \"temporarily unavailable\" texts", len(p.Tools), len(unavailableText))
	}
	for _, pr := range p.Prompts {
		if _, ok := promptTexts[pr.Name]; !ok {
			return nil, fmt.Errorf("protocol.json: prompt %q has no text", pr.Name)
		}
	}
	if len(p.Prompts) != len(promptTexts) {
		return nil, fmt.Errorf("protocol.json: %d prompts, %d prompt texts", len(p.Prompts), len(promptTexts))
	}
	return &p, nil
}

// compileOutputSchema prepares a published output schema for checking results
// the way the TypeScript server did. That server checked with zod, from which
// the schema was generated, and zod lets unknown members of an object through
// even where the generated schema says additionalProperties: false. Those
// restrictions are therefore dropped here; types, required members and enums
// are checked.
func compileOutputSchema(raw []byte) (*jsonschema.Resolved, error) {
	parsed, err := parseJS(raw)
	if err != nil {
		return nil, err
	}
	var relax func(v any)
	relax = func(v any) {
		switch t := v.(type) {
		case *jsx.Object:
			if extra, ok := t.Get("additionalProperties"); ok && extra == false {
				t.Delete("additionalProperties")
			}
			for _, k := range t.Keys() {
				child, _ := t.Get(k)
				relax(child)
			}
		case []any:
			for _, child := range t {
				relax(child)
			}
		}
	}
	relax(parsed)
	var schema jsonschema.Schema
	if err := json.Unmarshal(jsStringify(parsed), &schema); err != nil {
		return nil, err
	}
	return schema.Resolve(nil)
}

// checkOutput reports why a tool's JSON result does not match its output schema.
func (t *toolDef) checkOutput(text string) error {
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		return err
	}
	return t.output.Validate(value)
}

func compactJSON(raw json.RawMessage) (json.RawMessage, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// protocol is the decoded embedded file. A broken file is a build mistake,
// caught by any test in this package.
var protocol = func() *protocolDef {
	p, err := loadProtocol(protocolJSON)
	if err != nil {
		panic(err)
	}
	return p
}()
