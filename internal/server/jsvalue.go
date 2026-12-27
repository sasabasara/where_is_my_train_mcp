package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"

	"whereismytrain/internal/jsx"
)

// The TypeScript server read request bodies and tool results with JSON.parse
// and wrote log fields with JSON.stringify and template strings. The log lines
// must stay the same, so the same values are modelled here: a parsed JSON value
// is nil (null), bool, float64, string, []any or *jsx.Object (key order as
// JavaScript keeps it). jsUndefined stands for a missing property.

type undefinedValue struct{}

// jsUndefined is what reading a missing property gives.
var jsUndefined = undefinedValue{}

// maxParseDepth bounds nesting for parseJS. Nothing this server reads is
// nested deeper than a handful of levels.
const maxParseDepth = 200

var errTooDeep = errors.New("json nested too deeply")

// parseJS is JSON.parse. Numbers become float64 as in JavaScript (a number too
// large for a double becomes ±Inf).
func parseJS(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := parseJSValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after JSON value")
	}
	return v, nil
}

func parseJSValue(dec *json.Decoder, depth int) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		if depth >= maxParseDepth {
			return nil, errTooDeep
		}
		switch t {
		case '{':
			obj := jsx.NewObject()
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, errors.New("object key is not a string")
				}
				val, err := parseJSValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				obj.Set(key, val)
			}
			if _, err := dec.Token(); err != nil { // '}'
				return nil, err
			}
			return obj, nil
		case '[':
			arr := []any{}
			for dec.More() {
				val, err := parseJSValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				arr = append(arr, val)
			}
			if _, err := dec.Token(); err != nil { // ']'
				return nil, err
			}
			return arr, nil
		}
		return nil, errors.New("unexpected delimiter")
	case json.Number:
		f, err := strconv.ParseFloat(string(t), 64)
		if err != nil && !math.IsInf(f, 0) {
			return nil, err
		}
		return f, nil
	default: // string, bool, nil
		return t, nil
	}
}

// jsGet is v[key] for a property that only plain objects have (anything else,
// including a missing key, gives jsUndefined).
func jsGet(v any, key string) any {
	obj, ok := v.(*jsx.Object)
	if !ok || obj == nil {
		return jsUndefined
	}
	val, ok := obj.Get(key)
	if !ok {
		return jsUndefined
	}
	return val
}

// jsTruthy is Boolean(v).
func jsTruthy(v any) bool {
	switch t := v.(type) {
	case nil, undefinedValue:
		return false
	case bool:
		return t
	case float64:
		return t != 0 && !math.IsNaN(t)
	case string:
		return t != ""
	}
	return true
}

// jsNullish reports v == null (null or undefined).
func jsNullish(v any) bool {
	switch v.(type) {
	case nil, undefinedValue:
		return true
	}
	return false
}

// jsLength is v.length: defined for arrays and strings, undefined otherwise.
func jsLength(v any) any {
	switch t := v.(type) {
	case []any:
		return float64(len(t))
	case string:
		return float64(jsx.Len(t))
	}
	return jsUndefined
}

// jsString is String(v), as a template string converts a value.
func jsString(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case undefinedValue:
		return "undefined"
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		return jsx.NumStr(t)
	case string:
		return t
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			if !jsNullish(e) {
				parts[i] = jsString(e)
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// jsStringify is JSON.stringify(v) for a parsed JSON value. It always returns
// valid JSON; undefined at the top level is written as null (callers that need
// to drop undefined do so before calling).
func jsStringify(v any) []byte {
	var buf bytes.Buffer
	writeJS(&buf, v)
	return buf.Bytes()
}

func writeJS(buf *bytes.Buffer, v any) {
	switch t := v.(type) {
	case nil, undefinedValue:
		buf.WriteString("null")
	case bool:
		if t {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			buf.WriteString("null")
		} else {
			buf.WriteString(jsx.NumStr(t))
		}
	case string:
		buf.Write(jsx.MustMarshal(t))
	case []any:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeJS(buf, e)
		}
		buf.WriteByte(']')
	case *jsx.Object:
		buf.WriteByte('{')
		first := true
		for _, k := range t.Keys() {
			val, _ := t.Get(k)
			if _, undef := val.(undefinedValue); undef {
				continue
			}
			if !first {
				buf.WriteByte(',')
			}
			first = false
			buf.Write(jsx.MustMarshal(k))
			buf.WriteByte(':')
			writeJS(buf, val)
		}
		buf.WriteByte('}')
	default:
		buf.WriteString("null")
	}
}

// jsTypeName names a parsed JSON value the way zod's error messages do.
func jsTypeName(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64:
		if math.IsNaN(t) {
			return "nan"
		}
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case *jsx.Object:
		return "object"
	}
	return "undefined"
}
