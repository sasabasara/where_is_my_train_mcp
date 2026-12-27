// Package compat holds the rules that keep the server's output compatible with
// the recorded reference answers (internal/difftest), which it is compared with
// byte for byte: JSON with ordered keys and no HTML escaping, maps and sets in
// insertion order, number formatting and rounding, whitespace, UTF-16 string
// length and slicing, and ISO timestamps.
//
// These are JavaScript's rules. They are kept because the reference answers came
// from a server written in TypeScript.
package compat

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// Marshal writes v as JSON: compact, no HTML escaping, no trailing newline, and
// U+2028/U+2029 written raw.
func Marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	return unescapeLineSeparators(out), nil
}

// MustMarshal is Marshal for values that cannot fail to encode.
func MustMarshal(v any) []byte {
	b, err := Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// encoding/json always writes U+2028 and U+2029 as \u2028 and \u2029. Here they
// are written raw. Walk the escapes so that an escaped backslash followed by
// "u2028" is left alone.
func unescapeLineSeparators(b []byte) []byte {
	if !bytes.Contains(b, []byte(`\u202`)) {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' || i+1 >= len(b) {
			out = append(out, b[i])
			continue
		}
		if b[i+1] == 'u' && i+5 < len(b) {
			switch string(b[i+2 : i+6]) {
			case "2028":
				out = append(out, "\u2028"...)
				i += 5
				continue
			case "2029":
				out = append(out, "\u2029"...)
				i += 5
				continue
			}
		}
		out = append(out, b[i], b[i+1])
		i++
	}
	return out
}

type undefined struct{}

// Undefined marks a value that is left out of the JSON: an Object key set to
// Undefined keeps its position but is not written.
var Undefined = undefined{}

// IsUndefined reports whether v is the Undefined marker.
func IsUndefined(v any) bool { _, ok := v.(undefined); return ok }

// Object is a record with dynamic keys. Keys are written in a fixed order:
// canonical array-index keys ("0", "7", "42") first in ascending numeric order,
// then all other keys in the order they were first set. Not safe for concurrent
// mutation.
type Object struct {
	keys []string
	vals map[string]any
}

// NewObject returns an empty object.
func NewObject() *Object { return &Object{vals: map[string]any{}} }

// Set sets key to val. An existing key keeps its position. Returns o so
// calls can be chained.
func (o *Object) Set(key string, val any) *Object {
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = val
	return o
}

// Get returns the value of key and whether the key is present.
func (o *Object) Get(key string) (any, bool) { v, ok := o.vals[key]; return v, ok }

// Has reports whether key is present.
func (o *Object) Has(key string) bool { _, ok := o.vals[key]; return ok }

// Delete removes key, if present.
func (o *Object) Delete(key string) {
	if _, ok := o.vals[key]; !ok {
		return
	}
	delete(o.vals, key)
	for i, k := range o.keys {
		if k == key {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			break
		}
	}
}

// Len is the number of keys.
func (o *Object) Len() int { return len(o.keys) }

// Keys returns the keys in output order: integer keys ascending, then the others
// in insertion order.
func (o *Object) Keys() []string {
	var ints, rest []string
	for _, k := range o.keys {
		if isArrayIndex(k) {
			ints = append(ints, k)
		} else {
			rest = append(rest, k)
		}
	}
	if len(ints) > 1 {
		// Insertion sort keeps this dependency-free; these lists are tiny.
		for i := 1; i < len(ints); i++ {
			for j := i; j > 0 && indexValue(ints[j]) < indexValue(ints[j-1]); j-- {
				ints[j], ints[j-1] = ints[j-1], ints[j]
			}
		}
	}
	return append(ints, rest...)
}

func isArrayIndex(k string) bool {
	if k == "" || len(k) > 10 || (len(k) > 1 && k[0] == '0') {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < '0' || k[i] > '9' {
			return false
		}
	}
	return indexValue(k) <= 4294967294
}

func indexValue(k string) uint64 { n, _ := strconv.ParseUint(k, 10, 64); return n }

// MarshalJSON writes the object in the order of Keys, skipping Undefined.
func (o *Object) MarshalJSON() ([]byte, error) {
	if o == nil {
		return []byte("null"), nil
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	first := true
	for _, k := range o.Keys() {
		v := o.vals[k]
		if IsUndefined(v) {
			continue
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		buf.Write(MustMarshal(k))
		buf.WriteByte(':')
		b, err := Marshal(v)
		if err != nil {
			return nil, err
		}
		buf.Write(b)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// OMap is an ordered map: iteration follows first-insertion order, and
// setting an existing key keeps its position. Not safe for concurrent mutation.
type OMap[K comparable, V any] struct {
	keys []K
	vals map[K]V
}

// NewOMap returns an empty map.
func NewOMap[K comparable, V any]() *OMap[K, V] { return &OMap[K, V]{vals: map[K]V{}} }

func (m *OMap[K, V]) Set(k K, v V) {
	if _, ok := m.vals[k]; !ok {
		m.keys = append(m.keys, k)
	}
	m.vals[k] = v
}

func (m *OMap[K, V]) Get(k K) (V, bool) { v, ok := m.vals[k]; return v, ok }

// GetOr returns the value for k, or def when k is absent.
func (m *OMap[K, V]) GetOr(k K, def V) V {
	if v, ok := m.vals[k]; ok {
		return v
	}
	return def
}

func (m *OMap[K, V]) Has(k K) bool { _, ok := m.vals[k]; return ok }

func (m *OMap[K, V]) Delete(k K) {
	if _, ok := m.vals[k]; !ok {
		return
	}
	delete(m.vals, k)
	for i, x := range m.keys {
		if x == k {
			m.keys = append(m.keys[:i], m.keys[i+1:]...)
			break
		}
	}
}

func (m *OMap[K, V]) Len() int { return len(m.keys) }

// Keys returns the keys in insertion order. The slice is a copy.
func (m *OMap[K, V]) Keys() []K { return append([]K(nil), m.keys...) }

// Values returns the values in insertion order.
func (m *OMap[K, V]) Values() []V {
	out := make([]V, 0, len(m.keys))
	for _, k := range m.keys {
		out = append(out, m.vals[k])
	}
	return out
}

// Each calls f for every entry in insertion order.
func (m *OMap[K, V]) Each(f func(k K, v V)) {
	for _, k := range m.keys {
		f(k, m.vals[k])
	}
}

// OSet is an ordered set: unique values in first-insertion order.
type OSet[T comparable] struct{ m *OMap[T, struct{}] }

// NewOSet returns a set holding items, de-duplicated in order.
func NewOSet[T comparable](items ...T) *OSet[T] {
	s := &OSet[T]{m: NewOMap[T, struct{}]()}
	for _, it := range items {
		s.Add(it)
	}
	return s
}

func (s *OSet[T]) Add(v T)      { s.m.Set(v, struct{}{}) }
func (s *OSet[T]) Has(v T) bool { return s.m.Has(v) }
func (s *OSet[T]) Delete(v T)   { s.m.Delete(v) }
func (s *OSet[T]) Len() int     { return s.m.Len() }

// Values returns the members in insertion order. The slice is a copy.
func (s *OSet[T]) Values() []T { return s.m.Keys() }

// Unique returns items without repeats, in order of first appearance.
func Unique[T comparable](items []T) []T { return NewOSet(items...).Values() }

// Round rounds to the nearest integer, halves towards +Infinity (-2.5 gives -2,
// where math.Round gives -3).
func Round(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	r := math.Floor(x)
	if x-r >= 0.5 {
		r++
	}
	return r
}

// NumStr is x as text, by the same rule as JSON number formatting; NaN and the
// infinities are "NaN", "Infinity" and "-Infinity", and -0 is "0".
func NumStr(x float64) string {
	if math.IsNaN(x) {
		return "NaN"
	}
	if math.IsInf(x, 1) {
		return "Infinity"
	}
	if math.IsInf(x, -1) {
		return "-Infinity"
	}
	if x == 0 {
		return "0"
	}
	return string(MustMarshal(x))
}

// Space is the body of a regexp character class matching all whitespace:
// Unicode's space separators, the ASCII white space, U+2028, U+2029 and U+FEFF.
// Go's \s is ASCII only, so write "[" + compat.Space + "]" instead of \s
// (and "[^" + compat.Space + "]" instead of \S) where that set is meant.
const Space = `\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}`

// IsSpace reports whether r is whitespace: the characters of Space.
func IsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

// Trim removes leading and trailing whitespace, as IsSpace defines it.
func Trim(s string) string { return strings.TrimFunc(s, IsSpace) }

// Len is the length of s in UTF-16 code units.
func Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// Slice returns the part of s from start up to end, both counted in UTF-16 code
// units. A negative index counts from the end of s, and one out of range is
// clamped; pass end = math.MaxInt for the rest of s. A cut through a surrogate
// pair yields U+FFFD, because a Go string cannot hold a lone surrogate.
func Slice(s string, start, end int) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	n := len(s)
	var units []uint16
	if !ascii {
		units = utf16.Encode([]rune(s))
		n = len(units)
	}
	clamp := func(i int) int {
		if i < 0 {
			i += n
			if i < 0 {
				i = 0
			}
		}
		if i > n {
			i = n
		}
		return i
	}
	start, end = clamp(start), clamp(end)
	if start >= end {
		return ""
	}
	if ascii {
		return s[start:end]
	}
	return string(utf16.Decode(units[start:end]))
}

// ISOString is t in ISO 8601 form: UTC with millisecond precision.
func ISOString(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
