package feeds

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"whereismytrain/internal/jsx"
)

// Value is one leaf of an MTA JSON feed (alerts, elevator outages, equipment
// list), kept as JavaScript saw it after JSON.parse. The TypeScript server read
// these fields untyped: it tested them for truthiness, compared them with ===,
// passed them through Number(), and copied them into tool output, where an
// absent key, null and "" each come out differently. A Go string or *string
// cannot carry all of that, so every leaf is a Value and the consumer picks the
// same read the TypeScript used:
//
//	item.isupcomingoutage !== 'Y'      !item.IsUpcomingOutage.Is("Y")
//	typeof sortOrder !== 'string'      _, ok := sel.SortOrder.Str(); !ok
//	p.end ? Number(p.end) * 1000 : …   if p.End.Truthy() { p.End.Number() * 1000 }
//	station: item.station              obj.Set("station", item.Station.JS())
//	item.estimatedreturntoservice || null
//	                                   if v.Truthy() { v.JS() } else { nil }
//
// The zero Value is an absent key (undefined). Values are immutable.
type Value struct {
	kind valueKind
	num  float64
	// str is the string for a JSON string, and the compact JSON text for an
	// object or array.
	str string
}

type valueKind uint8

const (
	kindUndefined valueKind = iota
	kindNull
	kindBool
	kindNumber
	kindString
	kindObject
	kindArray
)

// StringValue returns the Value of a JSON string. Handy in tests.
func StringValue(s string) Value { return Value{kind: kindString, str: s} }

// NumberValue returns the Value of a JSON number.
func NumberValue(n float64) Value { return Value{kind: kindNumber, num: n} }

// UnmarshalJSON keeps the value as JSON.parse would produce it.
func (v *Value) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return errors.New("feeds: empty JSON value")
	}
	switch b[0] {
	case 'n':
		*v = Value{kind: kindNull}
	case 't':
		*v = Value{kind: kindBool, num: 1}
	case 'f':
		*v = Value{kind: kindBool}
	case '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*v = Value{kind: kindString, str: s}
	case '{', '[':
		var compact bytes.Buffer
		if err := json.Compact(&compact, b); err != nil {
			return err
		}
		kind := kindObject
		if b[0] == '[' {
			kind = kindArray
		}
		*v = Value{kind: kind, str: compact.String()}
	default:
		// A JSON number is a valid Go float literal; like JSON.parse, take the
		// nearest double (a number out of range becomes ±Infinity).
		n, err := strconv.ParseFloat(string(b), 64)
		if err != nil && !math.IsInf(n, 0) {
			return err
		}
		*v = Value{kind: kindNumber, num: n}
	}
	return nil
}

// MarshalJSON writes the value as JSON.stringify would. An absent value has no
// JSON form; it is written as null, which is what JSON.stringify does for
// undefined inside an array. Inside an object use JS() with jsx.Object, or the
// `omitzero` struct tag, so that the key is dropped instead.
func (v Value) MarshalJSON() ([]byte, error) {
	if v.kind == kindUndefined {
		return []byte("null"), nil
	}
	return jsx.Marshal(v.JS())
}

// JS returns the value for tool output built with jsx.Object / jsx.Marshal:
// jsx.Undefined for an absent key (the key is then dropped, as JSON.stringify
// drops undefined), nil for null, and otherwise a string, float64 or bool.
// An object or array comes back as json.RawMessage, as it was received
// (compacted, keys in feed order).
func (v Value) JS() any {
	switch v.kind {
	case kindUndefined:
		return jsx.Undefined
	case kindNull:
		return nil
	case kindBool:
		return v.num != 0
	case kindNumber:
		if math.IsNaN(v.num) || math.IsInf(v.num, 0) {
			return nil // JSON.stringify(Infinity) is "null"
		}
		if v.num == 0 {
			return 0.0 // JSON.stringify(-0) is "0"
		}
		return v.num
	case kindString:
		return v.str
	default:
		return json.RawMessage(v.str)
	}
}

// Defined reports whether the key was present (x !== undefined). A present
// null is defined.
func (v Value) Defined() bool { return v.kind != kindUndefined }

// IsNull reports whether the value is JSON null (x === null).
func (v Value) IsNull() bool { return v.kind == kindNull }

// Nullish reports whether the value is absent or null (x == null); it is the
// test behind `x ?? fallback` and `x?.y`.
func (v Value) Nullish() bool { return v.kind == kindUndefined || v.kind == kindNull }

// Truthy is the JavaScript truth value: false for an absent key, null, false,
// 0, NaN and "". It is the test behind `if (x)`, `x || fallback`, `!x` and
// `.filter(Boolean)`.
func (v Value) Truthy() bool {
	switch v.kind {
	case kindUndefined, kindNull:
		return false
	case kindBool:
		return v.num != 0
	case kindNumber:
		return v.num != 0 && !math.IsNaN(v.num)
	case kindString:
		return v.str != ""
	default:
		return true
	}
}

// Str returns the string and true when the value is a JSON string
// (typeof x === 'string'), and "", false for anything else.
func (v Value) Str() (string, bool) {
	if v.kind == kindString {
		return v.str, true
	}
	return "", false
}

// Is reports whether the value is exactly the string s (x === s).
func (v Value) Is(s string) bool { return v.kind == kindString && v.str == s }

// Number is Number(x): the number itself, a numeric string parsed the way
// JavaScript parses it ("1790208715" and 1790208715 give the same result),
// 0 for null, "" and false, 1 for true, and NaN for an absent key and for
// anything that is not a number.
func (v Value) Number() float64 {
	switch v.kind {
	case kindNull:
		return 0
	case kindBool, kindNumber:
		return v.num
	case kindString:
		return StringToNumber(v.str)
	case kindArray:
		// Number([]) is 0 and Number([x]) is Number(String(x)).
		return StringToNumber(v.String())
	default:
		return math.NaN()
	}
}

// String is String(x), which is also what a template literal `${x}` produces:
// "undefined" for an absent key, "null" for null, the text of a string, and
// JavaScript's number formatting for a number.
func (v Value) String() string {
	switch v.kind {
	case kindUndefined:
		return "undefined"
	case kindNull:
		return "null"
	case kindBool:
		if v.num != 0 {
			return "true"
		}
		return "false"
	case kindNumber:
		return jsx.NumStr(v.num)
	case kindString:
		return v.str
	case kindArray:
		// Array.prototype.join: null and undefined elements are empty.
		var elems []Value
		if json.Unmarshal([]byte(v.str), &elems) != nil {
			return ""
		}
		parts := make([]string, len(elems))
		for i, e := range elems {
			if !e.Nullish() {
				parts[i] = e.String()
			}
		}
		return strings.Join(parts, ",")
	default:
		return "[object Object]"
	}
}

// StrDecimalLiteral of the ECMAScript StringToNumber grammar, with its sign.
var decimalLiteral = regexp.MustCompile(`^[+-]?(?:Infinity|(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?)$`)

// StringToNumber is Number(s) for a string: surrounding whitespace is ignored,
// "" is 0, decimal literals (with optional sign, fraction and exponent),
// "Infinity" and unsigned 0x / 0o / 0b integers are numbers, and everything
// else is NaN. strconv.ParseFloat alone is not the same: it also accepts
// "inf", "nan", hexadecimal floats and digit separators.
func StringToNumber(s string) float64 {
	s = jsx.Trim(s)
	if s == "" {
		return 0
	}
	if len(s) > 2 && s[0] == '0' {
		base := 0
		switch s[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			digits := s[2:]
			for i := 0; i < len(digits); i++ {
				if digitValue(digits[i]) >= base {
					return math.NaN()
				}
			}
			n, ok := new(big.Int).SetString(digits, base)
			if !ok {
				return math.NaN()
			}
			f, _ := new(big.Float).SetInt(n).Float64()
			return f
		}
	}
	if !decimalLiteral.MatchString(s) {
		return math.NaN()
	}
	// Out of range gives ±Inf or 0 together with an error; both are what
	// JavaScript returns.
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func digitValue(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return 99
}
