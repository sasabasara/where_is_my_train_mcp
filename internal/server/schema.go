package server

import (
	"fmt"
	"math"
	"strings"

	"whereismytrain/internal/jsx"
)

// Tool arguments are validated here against the tool's published input schema,
// with the outcome the TypeScript server had (zod behind the MCP SDK):
//
//   - a value of the wrong type, out of range, too long or outside an enum is a
//     tool result flagged isError whose text names the property;
//   - keys the schema does not have are dropped, not rejected (zod strips them,
//     even though the published schema says additionalProperties: false);
//   - null is not accepted for an optional property;
//   - the handler receives the known properties in schema order.
//
// The messages use zod's wording but never repeat the offending value, and at
// most maxIssues of them are listed: the TypeScript server answered a 90 KB bad
// input with up to 2.6 MB.

// maxIssues is how many validation problems one answer lists.
const maxIssues = 5

type propKind int

const (
	kindString propKind = iota
	kindNumber
	kindBoolean
	kindStringArray
)

type propSchema struct {
	name      string
	kind      propKind
	required  bool
	enum      []string
	maxLength int // -1: none
	min, max  *float64
}

// inputSchema is a tool's input schema reduced to what the validator checks.
type inputSchema struct {
	props []propSchema // in schema order
}

// compileInputSchema reads a published input schema. It accepts exactly the
// JSON Schema keywords the validator implements and fails on any other, so a
// schema change cannot silently go unchecked.
func compileInputSchema(raw []byte) (*inputSchema, error) {
	parsed, err := parseJS(raw)
	if err != nil {
		return nil, err
	}
	root, ok := parsed.(*jsx.Object)
	if !ok {
		return nil, fmt.Errorf("schema is not an object")
	}
	required := map[string]bool{}
	var props *jsx.Object
	for _, key := range root.Keys() {
		val, _ := root.Get(key)
		switch key {
		case "type":
			if val != "object" {
				return nil, fmt.Errorf(`schema type is %v, want "object"`, val)
			}
		case "properties":
			if props, ok = val.(*jsx.Object); !ok {
				return nil, fmt.Errorf("properties is not an object")
			}
		case "required":
			names, ok := val.([]any)
			if !ok {
				return nil, fmt.Errorf("required is not an array")
			}
			for _, n := range names {
				name, ok := n.(string)
				if !ok {
					return nil, fmt.Errorf("required holds a non-string")
				}
				required[name] = true
			}
		case "additionalProperties":
			// The TypeScript server published false but dropped unknown keys
			// instead of rejecting them; the validator does the same.
			if val != false {
				return nil, fmt.Errorf("additionalProperties is %v, want false", val)
			}
		case "$schema":
		default:
			return nil, fmt.Errorf("unsupported schema keyword %q", key)
		}
	}
	s := &inputSchema{}
	if props != nil {
		for _, name := range props.Keys() {
			val, _ := props.Get(name)
			p, err := compileProp(name, val)
			if err != nil {
				return nil, fmt.Errorf("property %q: %w", name, err)
			}
			p.required = required[name]
			delete(required, name)
			s.props = append(s.props, p)
		}
	}
	for name := range required {
		return nil, fmt.Errorf("required property %q is not declared", name)
	}
	return s, nil
}

func compileProp(name string, def any) (propSchema, error) {
	p := propSchema{name: name, maxLength: -1}
	obj, ok := def.(*jsx.Object)
	if !ok {
		return p, fmt.Errorf("not an object")
	}
	typ, _ := obj.Get("type")
	switch typ {
	case "string":
		p.kind = kindString
	case "number":
		p.kind = kindNumber
	case "boolean":
		p.kind = kindBoolean
	case "array":
		p.kind = kindStringArray
	default:
		return p, fmt.Errorf("unsupported type %v", typ)
	}
	for _, key := range obj.Keys() {
		val, _ := obj.Get(key)
		bad := func() (propSchema, error) {
			return p, fmt.Errorf("keyword %q does not apply or has an unexpected value", key)
		}
		switch key {
		case "type", "description":
		case "enum":
			vals, ok := val.([]any)
			if !ok || p.kind != kindString || len(vals) == 0 {
				return bad()
			}
			for _, v := range vals {
				s, ok := v.(string)
				if !ok {
					return bad()
				}
				p.enum = append(p.enum, s)
			}
		case "maxLength":
			n, ok := val.(float64)
			if !ok || p.kind != kindString || n < 0 || n != math.Trunc(n) {
				return bad()
			}
			p.maxLength = int(n)
		case "minimum", "maximum":
			n, ok := val.(float64)
			if !ok || p.kind != kindNumber {
				return bad()
			}
			if key == "minimum" {
				p.min = &n
			} else {
				p.max = &n
			}
		case "items":
			items, ok := val.(*jsx.Object)
			if !ok || p.kind != kindStringArray || items.Len() != 1 {
				return bad()
			}
			if t, _ := items.Get("type"); t != "string" {
				return bad()
			}
		default:
			return p, fmt.Errorf("unsupported keyword %q", key)
		}
	}
	if p.kind == kindStringArray && !obj.Has("items") {
		return p, fmt.Errorf("array without items")
	}
	return p, nil
}

// issueList collects validation problems: all are counted, the first
// maxIssues are kept.
type issueList struct {
	kept  []string
	total int
}

// more counts one problem and reports whether its text should be added.
func (l *issueList) more() bool {
	l.total++
	return len(l.kept) < maxIssues
}

func (l *issueList) add(msg string) {
	if l.more() {
		l.kept = append(l.kept, msg)
	}
}

// text joins the problems the way the TypeScript SDK did (one per line).
func (l *issueList) text() string {
	out := strings.Join(l.kept, "\n")
	if l.total > len(l.kept) {
		out += fmt.Sprintf("\n(and %d more)", l.total-len(l.kept))
	}
	return out
}

// validate checks args (the parsed "arguments" object) and returns the accepted
// arguments: the schema's properties that are present, in schema order. When
// the arguments are invalid it returns nil and the problems.
func (s *inputSchema) validate(args *jsx.Object) (*jsx.Object, *issueList) {
	out := jsx.NewObject()
	issues := &issueList{}
	for i := range s.props {
		p := &s.props[i]
		val, present := args.Get(p.name)
		if !present {
			if p.required {
				issues.add("Required at " + p.name)
			}
			continue
		}
		before := issues.total
		p.check(val, issues)
		if issues.total == before {
			out.Set(p.name, val)
		}
	}
	if issues.total > 0 {
		return nil, issues
	}
	return out, nil
}

func (p *propSchema) check(val any, issues *issueList) {
	at := " at " + p.name
	switch p.kind {
	case kindString:
		s, ok := val.(string)
		if !ok {
			if p.enum != nil {
				issues.add("Expected " + p.enumList() + ", received " + jsTypeName(val) + at)
			} else {
				issues.add("Expected string, received " + jsTypeName(val) + at)
			}
			return
		}
		if p.enum != nil {
			for _, e := range p.enum {
				if s == e {
					return
				}
			}
			// zod adds ", received '<value>'"; the value is left out.
			issues.add("Invalid enum value. Expected " + p.enumList() + at)
			return
		}
		if p.maxLength >= 0 && jsx.Len(s) > p.maxLength {
			issues.add(fmt.Sprintf("String must contain at most %d character(s)%s", p.maxLength, at))
		}
	case kindNumber:
		n, ok := val.(float64)
		switch {
		case !ok:
			issues.add("Expected number, received " + jsTypeName(val) + at)
		case math.IsInf(n, 0) || math.IsNaN(n):
			// A JSON number too large for a double. JavaScript reads it as
			// Infinity and zod lets it through; nothing here can use it.
			issues.add("Number must be finite" + at)
		case p.min != nil && n < *p.min:
			issues.add("Number must be greater than or equal to " + jsx.NumStr(*p.min) + at)
		case p.max != nil && n > *p.max:
			issues.add("Number must be less than or equal to " + jsx.NumStr(*p.max) + at)
		}
	case kindBoolean:
		if _, ok := val.(bool); !ok {
			issues.add("Expected boolean, received " + jsTypeName(val) + at)
		}
	case kindStringArray:
		arr, ok := val.([]any)
		if !ok {
			issues.add("Expected array, received " + jsTypeName(val) + at)
			return
		}
		for i, item := range arr {
			if _, ok := item.(string); !ok && issues.more() {
				issues.kept = append(issues.kept, fmt.Sprintf("Expected string, received %s at %s[%d]", jsTypeName(item), p.name, i))
			}
		}
	}
}

func (p *propSchema) enumList() string {
	quoted := make([]string, len(p.enum))
	for i, e := range p.enum {
		quoted[i] = "'" + e + "'"
	}
	return strings.Join(quoted, " | ")
}
