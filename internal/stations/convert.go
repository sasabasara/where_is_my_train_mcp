package stations

// Conversions that the station code depends on and that internal/compat does not
// cover: upper and lower case, text to number, UTF-8 decoding of files and HTTP
// bodies, and reading and writing JSON with its key order.

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"whereismytrain/internal/compat"
)

// ToLowerCase converts s to lower case by Unicode's default case conversion. It
// differs from strings.ToLower in the two places where Unicode's default case
// conversion is not one letter to one letter: "İ" (U+0130) becomes "i" followed
// by a combining dot above, and a capital sigma at the end of a word becomes
// "ς".
func ToLowerCase(s string) string {
	i := 0
	for i < len(s) && s[i] < utf8.RuneSelf && (s[i] < 'A' || s[i] > 'Z') {
		i++
	}
	if i == len(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteString(s[:i])
	for i < len(s) {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			b.WriteByte(c)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			b.WriteByte(c) // not UTF-8: leave the byte alone
		case r == 0x130:
			b.WriteString("i\u0307")
		case r == 0x3A3:
			if isFinalSigma(s, i, i+size) {
				b.WriteRune(0x3C2)
			} else {
				b.WriteRune(0x3C3)
			}
		default:
			b.WriteRune(unicode.ToLower(r))
		}
		i += size
	}
	return b.String()
}

// isFinalSigma is Unicode's Final_Sigma condition for the sigma at s[start:end]:
// preceded by a cased letter and not followed by one, in both directions
// skipping case-ignorable characters.
func isFinalSigma(s string, start, end int) bool {
	for i := end; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if isCaseIgnorable(r) {
			continue
		}
		if isCased(r) {
			return false
		}
		break
	}
	for i := start; i > 0; {
		r, size := utf8.DecodeLastRuneInString(s[:i])
		i -= size
		if isCaseIgnorable(r) {
			continue
		}
		return isCased(r)
	}
	return false
}

// isCased is the Unicode property Cased.
func isCased(r rune) bool {
	return unicode.In(r, unicode.Lu, unicode.Ll, unicode.Lt, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

// isCaseIgnorable is the Unicode property Case_Ignorable: marks, format
// characters, modifier letters and symbols, and the characters that may stand
// inside a word (Word_Break MidLetter, MidNumLet and Single_Quote).
func isCaseIgnorable(r rune) bool {
	switch r {
	case '\'', '.', ':', 0xB7, 0x387, 0x55F, 0x5F4, 0x2018, 0x2019, 0x2024, 0x2027,
		0xFE13, 0xFE52, 0xFE55, 0xFF07, 0xFF0E, 0xFF1A:
		return true
	}
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk)
}

// ToUpperCase converts s to upper case by Unicode's default case conversion. It
// differs from strings.ToUpper for the letters whose capital form is more than
// one letter: "ß" becomes "SS", "ﬁ" becomes "FI", and so on (specialUpper).
func ToUpperCase(s string) string {
	i := 0
	for i < len(s) && s[i] < utf8.RuneSelf && (s[i] < 'a' || s[i] > 'z') {
		i++
	}
	if i == len(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteString(s[:i])
	for i < len(s) {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			b.WriteByte(c)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteByte(c) // not UTF-8: leave the byte alone
		} else if special, ok := specialUpper[r]; ok {
			b.WriteString(special)
		} else {
			b.WriteRune(unicode.ToUpper(r))
		}
		i += size
	}
	return b.String()
}

// specialUpper holds the unconditional one-to-many uppercase mappings of
// Unicode's SpecialCasing.txt.
var specialUpper = map[rune]string{
	0x00DF: "\u0053\u0053", 0x0149: "\u02BC\u004E", 0x01F0: "\u004A\u030C", 0x0390: "\u0399\u0308\u0301",
	0x03B0: "\u03A5\u0308\u0301", 0x0587: "\u0535\u0552", 0x1E96: "\u0048\u0331", 0x1E97: "\u0054\u0308",
	0x1E98: "\u0057\u030A", 0x1E99: "\u0059\u030A", 0x1E9A: "\u0041\u02BE", 0x1F50: "\u03A5\u0313",
	0x1F52: "\u03A5\u0313\u0300", 0x1F54: "\u03A5\u0313\u0301", 0x1F56: "\u03A5\u0313\u0342",
	0x1F80: "\u1F08\u0399", 0x1F81: "\u1F09\u0399", 0x1F82: "\u1F0A\u0399", 0x1F83: "\u1F0B\u0399",
	0x1F84: "\u1F0C\u0399", 0x1F85: "\u1F0D\u0399", 0x1F86: "\u1F0E\u0399", 0x1F87: "\u1F0F\u0399",
	0x1F88: "\u1F08\u0399", 0x1F89: "\u1F09\u0399", 0x1F8A: "\u1F0A\u0399", 0x1F8B: "\u1F0B\u0399",
	0x1F8C: "\u1F0C\u0399", 0x1F8D: "\u1F0D\u0399", 0x1F8E: "\u1F0E\u0399", 0x1F8F: "\u1F0F\u0399",
	0x1F90: "\u1F28\u0399", 0x1F91: "\u1F29\u0399", 0x1F92: "\u1F2A\u0399", 0x1F93: "\u1F2B\u0399",
	0x1F94: "\u1F2C\u0399", 0x1F95: "\u1F2D\u0399", 0x1F96: "\u1F2E\u0399", 0x1F97: "\u1F2F\u0399",
	0x1F98: "\u1F28\u0399", 0x1F99: "\u1F29\u0399", 0x1F9A: "\u1F2A\u0399", 0x1F9B: "\u1F2B\u0399",
	0x1F9C: "\u1F2C\u0399", 0x1F9D: "\u1F2D\u0399", 0x1F9E: "\u1F2E\u0399", 0x1F9F: "\u1F2F\u0399",
	0x1FA0: "\u1F68\u0399", 0x1FA1: "\u1F69\u0399", 0x1FA2: "\u1F6A\u0399", 0x1FA3: "\u1F6B\u0399",
	0x1FA4: "\u1F6C\u0399", 0x1FA5: "\u1F6D\u0399", 0x1FA6: "\u1F6E\u0399", 0x1FA7: "\u1F6F\u0399",
	0x1FA8: "\u1F68\u0399", 0x1FA9: "\u1F69\u0399", 0x1FAA: "\u1F6A\u0399", 0x1FAB: "\u1F6B\u0399",
	0x1FAC: "\u1F6C\u0399", 0x1FAD: "\u1F6D\u0399", 0x1FAE: "\u1F6E\u0399", 0x1FAF: "\u1F6F\u0399",
	0x1FB2: "\u1FBA\u0399", 0x1FB3: "\u0391\u0399", 0x1FB4: "\u0386\u0399", 0x1FB6: "\u0391\u0342",
	0x1FB7: "\u0391\u0342\u0399", 0x1FBC: "\u0391\u0399", 0x1FC2: "\u1FCA\u0399", 0x1FC3: "\u0397\u0399",
	0x1FC4: "\u0389\u0399", 0x1FC6: "\u0397\u0342", 0x1FC7: "\u0397\u0342\u0399", 0x1FCC: "\u0397\u0399",
	0x1FD2: "\u0399\u0308\u0300", 0x1FD3: "\u0399\u0308\u0301", 0x1FD6: "\u0399\u0342",
	0x1FD7: "\u0399\u0308\u0342", 0x1FE2: "\u03A5\u0308\u0300", 0x1FE3: "\u03A5\u0308\u0301",
	0x1FE4: "\u03A1\u0313", 0x1FE6: "\u03A5\u0342", 0x1FE7: "\u03A5\u0308\u0342", 0x1FF2: "\u1FFA\u0399",
	0x1FF3: "\u03A9\u0399", 0x1FF4: "\u038F\u0399", 0x1FF6: "\u03A9\u0342", 0x1FF7: "\u03A9\u0342\u0399",
	0x1FFC: "\u03A9\u0399", 0xFB00: "\u0046\u0046", 0xFB01: "\u0046\u0049", 0xFB02: "\u0046\u004C",
	0xFB03: "\u0046\u0046\u0049", 0xFB04: "\u0046\u0046\u004C", 0xFB05: "\u0053\u0054", 0xFB06: "\u0053\u0054",
	0xFB13: "\u0544\u0546", 0xFB14: "\u0544\u0535", 0xFB15: "\u0544\u053B", 0xFB16: "\u054E\u0546",
	0xFB17: "\u0544\u053D",
}

// ToNumber is the number that a whole string stands for: surrounding whitespace
// is ignored, "" is 0, "0x1F"/"0o17"/"0b11" are integers, and anything that is
// not a complete numeric literal is NaN ("12abc", "1,5", "1_000").
func ToNumber(s string) float64 {
	s = compat.Trim(s)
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
			if n, ok := digitsToNumber(s[2:], base); ok {
				return n
			}
			return math.NaN()
		}
	}
	switch s {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if !isDecimalLiteral(s) {
		return math.NaN()
	}
	f, _ := strconv.ParseFloat(s, 64) // out of range gives ±Inf or 0
	return f
}

// isDecimalLiteral reports whether s is [+-] digits [. digits] [e [+-] digits]
// with digits on at least one side of the point.
func isDecimalLiteral(s string) bool {
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	digits := func() int {
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		return i - start
	}
	n := digits()
	if i < len(s) && s[i] == '.' {
		i++
		n += digits()
	}
	if n == 0 {
		return false
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if digits() == 0 {
			return false
		}
	}
	return i == len(s)
}

// digitsToNumber converts a string made only of digits of the base to the
// nearest float64. ok is false for an empty string or a foreign character.
func digitsToNumber(digits string, base int) (float64, bool) {
	if digits == "" {
		return 0, false
	}
	for i := 0; i < len(digits); i++ {
		if digitValue(digits[i]) >= base {
			return 0, false
		}
	}
	if len(digits) <= 15 {
		n, err := strconv.ParseUint(digits, base, 64)
		if err == nil {
			return float64(n), true
		}
	}
	if base == 10 {
		f, _ := strconv.ParseFloat(digits, 64)
		return f, true
	}
	n, ok := new(big.Int).SetString(digits, base)
	if !ok {
		return 0, false
	}
	f, _ := new(big.Float).SetInt(n).Float64()
	return f, true
}

func digitValue(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'Z':
		return int(c-'A') + 10
	}
	return 99
}

// parseInt is the integer that a string starts with: leading whitespace and a
// sign are accepted, "0x" switches to hexadecimal, and reading stops at the
// first character that is not a digit. No digits at all is NaN.
func parseInt(s string) float64 {
	s = strings.TrimLeftFunc(s, compat.IsSpace)
	negative := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		negative = s[0] == '-'
		s = s[1:]
	}
	base := 10
	if len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		base = 16
		s = s[2:]
	}
	end := 0
	for end < len(s) && digitValue(s[end]) < base {
		end++
	}
	n, ok := digitsToNumber(s[:end], base)
	if !ok {
		return math.NaN()
	}
	if negative {
		return -n
	}
	return n
}

// decodeUTF8 turns the bytes of a file or an HTTP body into text: every
// ill-formed sequence becomes one U+FFFD, where the sequence ends at the first
// byte that cannot continue it (the WHATWG Encoding Standard's UTF-8 decoder). A
// byte order mark is kept; callers that need it gone remove it (see stripBOM).
func decodeUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b) + 8)
	var codePoint rune
	needed, seen := 0, 0
	lower, upper := byte(0x80), byte(0xBF)
	for i := 0; i < len(b); i++ {
		c := b[i]
		if needed == 0 {
			switch {
			case c <= 0x7F:
				out.WriteByte(c)
			case c >= 0xC2 && c <= 0xDF:
				needed, codePoint = 1, rune(c&0x1F)
			case c >= 0xE0 && c <= 0xEF:
				if c == 0xE0 {
					lower = 0xA0
				}
				if c == 0xED {
					upper = 0x9F
				}
				needed, codePoint = 2, rune(c&0x0F)
			case c >= 0xF0 && c <= 0xF4:
				if c == 0xF0 {
					lower = 0x90
				}
				if c == 0xF4 {
					upper = 0x8F
				}
				needed, codePoint = 3, rune(c&0x07)
			default:
				out.WriteRune(utf8.RuneError)
			}
			continue
		}
		if c < lower || c > upper {
			// The sequence ends here; this byte starts over
			codePoint, needed, seen = 0, 0, 0
			lower, upper = 0x80, 0xBF
			out.WriteRune(utf8.RuneError)
			i--
			continue
		}
		lower, upper = 0x80, 0xBF
		codePoint = codePoint<<6 | rune(c&0x3F)
		seen++
		if seen == needed {
			out.WriteRune(codePoint)
			codePoint, needed, seen = 0, 0, 0
		}
	}
	if needed != 0 {
		out.WriteRune(utf8.RuneError)
	}
	return out.String()
}

// stripBOM removes a leading UTF-8 byte order mark. It is for HTTP bodies; the
// cache readers keep the mark, for compatibility with the recorded results.
func stripBOM(b []byte) []byte {
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
}

// errJSONSyntax is the error of parseJSON for text that is not JSON.
var errJSONSyntax = errors.New("Unexpected token in JSON")

// parseJSON parses a JSON text. The result is made of nil, bool, float64,
// string, []any and *compat.Object, so that objects keep their key order when
// they are written back with stringifyJSON.
//
// An escaped lone surrogate ("\ud800") becomes U+FFFD, because a Go string
// cannot hold it.
func parseJSON(text string) (any, error) {
	data := []byte(text)
	if !json.Valid(data) {
		return nil, errJSONSyntax
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := readJSONValue(dec)
	if err != nil {
		return nil, errJSONSyntax
	}
	return v, nil
}

func readJSONValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '[':
			list := []any{}
			for dec.More() {
				v, err := readJSONValue(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			}
			_, err := dec.Token() // ]
			return list, err
		case '{':
			obj := compat.NewObject()
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return nil, err
				}
				name, ok := key.(string)
				if !ok {
					return nil, errJSONSyntax
				}
				v, err := readJSONValue(dec)
				if err != nil {
					return nil, err
				}
				obj.Set(name, v)
			}
			_, err := dec.Token() // }
			return obj, err
		}
		return nil, errJSONSyntax
	case json.Number:
		f, _ := strconv.ParseFloat(string(t), 64) // out of range (1e400) gives ±Inf
		return f, nil
	default: // string, bool, nil
		return tok, nil
	}
}

// stringifyJSON writes a value made by parseJSON as compact JSON (and
// map[string]any, whose keys have no order and are written sorted).
func stringifyJSON(v any) []byte {
	var buf bytes.Buffer
	writeJSON(&buf, v)
	return buf.Bytes()
}

func writeJSON(buf *bytes.Buffer, v any) {
	switch x := plainValue(v).(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		buf.WriteString(strconv.FormatBool(x))
	case float64:
		switch {
		case math.IsNaN(x) || math.IsInf(x, 0):
			buf.WriteString("null")
		case x == 0:
			buf.WriteString("0") // -0 is written as 0
		default:
			buf.Write(compat.MustMarshal(x))
		}
	case string:
		buf.Write(compat.MustMarshal(x))
	case []any:
		buf.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeJSON(buf, item)
		}
		buf.WriteByte(']')
	case *compat.Object:
		buf.WriteByte('{')
		for i, key := range x.Keys() {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(compat.MustMarshal(key))
			buf.WriteByte(':')
			item, _ := x.Get(key)
			writeJSON(buf, item)
		}
		buf.WriteByte('}')
	default:
		buf.Write(compat.MustMarshal(x))
	}
}

// plainValue brings a decoded JSON value to the forms the helpers below handle:
// nil, bool, float64, string, []any, *compat.Object or map[string]any. Go numbers
// of other types (hand-written rows in tests, json.Number) become float64.
func plainValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		f, _ := strconv.ParseFloat(string(x), 64)
		return f
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case int32:
		return float64(x)
	case float32:
		return float64(x)
	case *compat.Object:
		if x == nil {
			return nil
		}
	case map[string]any:
		if x == nil {
			return nil
		}
	}
	return v
}

// valTruthy is the truth value of a decoded JSON value: false for null, false, 0,
// NaN and "".
func valTruthy(v any) bool {
	switch x := plainValue(v).(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	}
	return true // objects and arrays
}

// valString is a decoded JSON value as text: a string as it is, the elements of
// an array joined with "," (null is empty), and "[object Object]" for an object.
func valString(v any) string {
	switch x := plainValue(v).(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return compat.NumStr(x)
	case string:
		return x
	case []any:
		parts := make([]string, len(x))
		for i, item := range x {
			if plainValue(item) != nil {
				parts[i] = valString(item)
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// valNumber is a decoded JSON value as a number: false, null and "" are 0, true is
// 1, and what is not a number is NaN. present is false for a missing property,
// which is NaN.
func valNumber(v any, present bool) float64 {
	if !present {
		return math.NaN()
	}
	switch x := plainValue(v).(type) {
	case nil:
		return 0
	case bool:
		if x {
			return 1
		}
		return 0
	case float64:
		return x
	case string:
		return ToNumber(x)
	case []any:
		return ToNumber(valString(x))
	}
	return math.NaN()
}

// valProperty is the property key of a decoded JSON value and whether it is
// present: only objects have the properties this package reads.
func valProperty(v any, key string) (any, bool) {
	switch x := plainValue(v).(type) {
	case *compat.Object:
		return x.Get(key)
	case map[string]any:
		item, ok := x[key]
		return item, ok
	}
	return nil, false
}
