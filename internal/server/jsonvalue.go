package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"

	"whereismytrain/internal/compat"
)

// Decoded JSON values, and how the log lines write them; the recorded lines
// (testdata/logging.json) pin the format down. A parsed JSON value is nil (null),
// bool, float64, string, []any or *compat.Object (which keeps the key order).
// undefined stands for a missing property.

type undefinedValue struct{}

// undefined is what reading a missing property gives.
var undefined = undefinedValue{}

// maxParseDepth bounds nesting for parseJSON. Nothing this server reads is
// nested deeper than a handful of levels.
const maxParseDepth = 200

var errTooDeep = errors.New("json nested too deeply")

// parseJSON parses one JSON text. Numbers become float64 (a number too large for
// it becomes ±Inf).
func parseJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := parseJSONValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after JSON value")
	}
	return v, nil
}

func parseJSONValue(dec *json.Decoder, depth int) (any, error) {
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
			obj := compat.NewObject()
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, errors.New("object key is not a string")
				}
				val, err := parseJSONValue(dec, depth+1)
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
				val, err := parseJSONValue(dec, depth+1)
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

// valGet is the property key of an object. Anything that is not an object, and a
// missing key, gives undefined.
func valGet(v any, key string) any {
	obj, ok := v.(*compat.Object)
	if !ok || obj == nil {
		return undefined
	}
	val, ok := obj.Get(key)
	if !ok {
		return undefined
	}
	return val
}

// valTruthy is the truth value of v: false for undefined, null, false, 0, NaN and
// ""; true for everything else, empty objects and arrays included.
func valTruthy(v any) bool {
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

// valNullish reports whether v is null or undefined.
func valNullish(v any) bool {
	switch v.(type) {
	case nil, undefinedValue:
		return true
	}
	return false
}

// valLength is the number of elements of an array or of UTF-16 code units of a
// string, and undefined for anything else.
func valLength(v any) any {
	switch t := v.(type) {
	case []any:
		return float64(len(t))
	case string:
		return float64(compat.Len(t))
	}
	return undefined
}

// valString is v as text in a log line: a string as it is, the elements of an
// array joined with "," (null and undefined are empty), and "[object Object]" for
// an object.
func valString(v any) string {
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
		return compat.NumStr(t)
	case string:
		return t
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			if !valNullish(e) {
				parts[i] = valString(e)
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// valJSON is a parsed JSON value written as compact JSON. It always returns
// valid JSON; undefined at the top level is written as null (callers that need
// to drop undefined do so before calling).
func valJSON(v any) []byte {
	var buf bytes.Buffer
	writeValue(&buf, v)
	return buf.Bytes()
}

func writeValue(buf *bytes.Buffer, v any) {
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
			buf.WriteString(compat.NumStr(t))
		}
	case string:
		buf.Write(compat.MustMarshal(t))
	case []any:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeValue(buf, e)
		}
		buf.WriteByte(']')
	case *compat.Object:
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
			buf.Write(compat.MustMarshal(k))
			buf.WriteByte(':')
			writeValue(buf, val)
		}
		buf.WriteByte('}')
	default:
		buf.WriteString("null")
	}
}

// valTypeName names a parsed JSON value for an "Expected ..., received ..." message.
func valTypeName(v any) string {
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
	case *compat.Object:
		return "object"
	}
	return "undefined"
}
