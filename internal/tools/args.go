package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"

	"whereismytrain/internal/jsx"
)

// Tool arguments, read the way the TypeScript handlers read them.
//
// The MCP layer validates arguments against the tool's input schema before a
// handler runs, so a handler normally sees only strings, numbers, booleans and
// string lists under the schema's keys. The handlers were nevertheless written
// against "any": a missing key, null and "" each take their own path through
// `args?.station?.trim() || ""`, `args.limit ?? 5` or `args.lat === undefined`.
// The readers below keep those three apart. A value of another JSON type than
// the schema's is an error: Call returns it before the handler does anything.

// arguments is the args object of one call.
type arguments struct {
	// null: the handler was called with null instead of an object. `args?.x`
	// is then undefined and `args.x` throws a TypeError.
	null   bool
	fields map[string]json.RawMessage
}

// parseArguments reads the raw JSON arguments: an object, or null.
func parseArguments(raw json.RawMessage) (arguments, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return arguments{null: true}, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return arguments{}, fmt.Errorf("arguments are not a JSON object: %w", err)
	}
	if fields == nil {
		return arguments{null: true}, nil
	}
	return arguments{fields: fields}, nil
}

// presence says what an argument is in JavaScript terms.
type presence uint8

const (
	missing presence = iota // undefined: the key is not there
	null                    // null
	given                   // a value of the expected type
)

func (a arguments) raw(key string) (json.RawMessage, presence) {
	raw, ok := a.fields[key]
	if !ok {
		return nil, missing
	}
	raw = bytes.TrimSpace(raw)
	if bytes.Equal(raw, []byte("null")) {
		return nil, null
	}
	return raw, given
}

// stringArg is a string argument.
type stringArg struct {
	value string
	is    presence
}

func (a arguments) stringArg(key string) (stringArg, error) {
	raw, is := a.raw(key)
	if is != given {
		return stringArg{is: is}, nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return stringArg{}, fmt.Errorf("argument %q is not a string", key)
	}
	return stringArg{value: value, is: given}, nil
}

// trimmed is `args?.x?.trim() || ""`.
func (s stringArg) trimmed() string {
	if s.is != given {
		return ""
	}
	return jsx.Trim(s.value)
}

// truthy is the JavaScript truth value: a string with something in it.
func (s stringArg) truthy() bool { return s.is == given && s.value != "" }

// orEmpty is the string for the places where the TypeScript only tests the
// argument for truthiness before using it: "" stands for undefined, null and "".
func (s stringArg) orEmpty() string {
	if s.is != given {
		return ""
	}
	return s.value
}

// numberArg is a number argument.
type numberArg struct {
	value float64
	is    presence
}

func (a arguments) numberArg(key string) (numberArg, error) {
	raw, is := a.raw(key)
	if is != given {
		return numberArg{is: is}, nil
	}
	var value float64
	if err := json.Unmarshal(raw, &value); err != nil || len(raw) == 0 || raw[0] == '"' {
		return numberArg{}, fmt.Errorf("argument %q is not a number", key)
	}
	return numberArg{value: value, is: given}, nil
}

// clampLimit is Math.min(Math.max(Math.trunc(limit ?? 5) || 5, 1), max).
func clampLimit(limit numberArg, max float64) int {
	n := 5.0
	if limit.is == given {
		n = limit.value
	}
	n = math.Trunc(n)
	if n == 0 || math.IsNaN(n) {
		n = 5
	}
	return int(math.Min(math.Max(n, 1), max))
}

// boolArg is a boolean argument.
type boolArg struct {
	value bool
	is    presence
}

func (a arguments) boolArg(key string) (boolArg, error) {
	raw, is := a.raw(key)
	if is != given {
		return boolArg{is: is}, nil
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return boolArg{}, fmt.Errorf("argument %q is not a boolean", key)
	}
	return boolArg{value: value, is: given}, nil
}

// truthy is the JavaScript truth value: true only for true.
func (b boolArg) truthy() bool { return b.is == given && b.value }

// stringListArg is an argument that is a list of strings.
type stringListArg struct {
	values []string
	is     presence
}

func (a arguments) stringListArg(key string) (stringListArg, error) {
	raw, is := a.raw(key)
	if is != given {
		return stringListArg{is: is}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return stringListArg{}, fmt.Errorf("argument %q is not a list", key)
	}
	values := make([]string, len(items))
	for i, item := range items {
		if item = bytes.TrimSpace(item); len(item) == 0 || item[0] != '"' {
			return stringListArg{}, fmt.Errorf("argument %q is not a list of strings", key)
		}
		if err := json.Unmarshal(item, &values[i]); err != nil {
			return stringListArg{}, fmt.Errorf("argument %q is not a list of strings", key)
		}
	}
	return stringListArg{values: values, is: given}, nil
}
