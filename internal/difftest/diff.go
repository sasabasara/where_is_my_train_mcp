package difftest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// node is a JSON value that remembers the order of object keys and the spelling of numbers,
// because the answers are compared as text: {"a":1,"b":2} and {"b":2,"a":1} are a mismatch.
type node struct {
	kind byte // 'o' object, 'a' array, 's' string, 'n' number, 'b' bool, 'z' null
	keys []string
	vals []*node
	text string // string value, number literal, "true"/"false", "null"
}

func parseOrdered(text string) (*node, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	n, err := parseValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err == nil {
		return nil, fmt.Errorf("more than one JSON value")
	}
	return n, nil
}

func parseValue(dec *json.Decoder) (*node, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			n := &node{kind: 'o'}
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return nil, err
				}
				val, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				n.keys = append(n.keys, key.(string))
				n.vals = append(n.vals, val)
			}
			_, err := dec.Token()
			return n, err
		case '[':
			n := &node{kind: 'a'}
			for dec.More() {
				val, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				n.vals = append(n.vals, val)
			}
			_, err := dec.Token()
			return n, err
		}
		return nil, fmt.Errorf("unexpected %q", v)
	case string:
		return &node{kind: 's', text: v}, nil
	case json.Number:
		return &node{kind: 'n', text: v.String()}, nil
	case bool:
		return &node{kind: 'b', text: strconv.FormatBool(v)}, nil
	case nil:
		return &node{kind: 'z', text: "null"}, nil
	}
	return nil, fmt.Errorf("unexpected token %v", tok)
}

const diffValueLimit = 160

// show renders a value for a mismatch report: short values whole, long ones cut.
func (n *node) show() string {
	var b strings.Builder
	n.write(&b)
	return clip(b.String(), diffValueLimit)
}

func (n *node) write(b *strings.Builder) {
	switch n.kind {
	case 'o':
		b.WriteByte('{')
		for i, k := range n.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(k))
			b.WriteByte(':')
			n.vals[i].write(b)
			if b.Len() > 4*diffValueLimit {
				break
			}
		}
		b.WriteByte('}')
	case 'a':
		b.WriteByte('[')
		for i, v := range n.vals {
			if i > 0 {
				b.WriteByte(',')
			}
			v.write(b)
			if b.Len() > 4*diffValueLimit {
				break
			}
		}
		b.WriteByte(']')
	case 's':
		b.WriteString(strconv.Quote(n.text))
	default:
		b.WriteString(n.text)
	}
}

func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("… (%d bytes)", len(s))
}

// FirstDiff explains where two JSON texts first differ, in document order: the JSON path and
// both values, never the whole payload. It returns "" when the texts are identical.
func FirstDiff(want, got string) string {
	if want == got {
		return ""
	}
	w, werr := parseOrdered(want)
	g, gerr := parseOrdered(got)
	switch {
	case werr != nil && gerr != nil:
		return "neither text is JSON; " + byteDiff(want, got)
	case gerr != nil:
		return fmt.Sprintf("got text is not JSON (%v): %s", gerr, strconv.Quote(clip(got, diffValueLimit)))
	case werr != nil:
		return fmt.Sprintf("want text is not JSON (%v) but got text is: %s", werr, strconv.Quote(clip(got, diffValueLimit)))
	}
	if d := diffNodes("$", w, g); d != "" {
		return d
	}
	return "the JSON values are equal but the text is not (escaping, number spelling or whitespace); " + byteDiff(want, got)
}

func diffNodes(path string, w, g *node) string {
	if w.kind != g.kind {
		return fmt.Sprintf("%s: want %s, got %s", path, w.show(), g.show())
	}
	switch w.kind {
	case 'o':
		for i := 0; i < len(w.keys) || i < len(g.keys); i++ {
			switch {
			case i >= len(g.keys):
				return fmt.Sprintf("%s: missing key %q (want %s)", path, w.keys[i], w.vals[i].show())
			case i >= len(w.keys):
				return fmt.Sprintf("%s: unexpected key %q (got %s)", path, g.keys[i], g.vals[i].show())
			case w.keys[i] != g.keys[i]:
				_, wantHas := indexOf(w.keys, g.keys[i])
				at, gotHas := indexOf(g.keys, w.keys[i])
				switch {
				case !gotHas:
					return fmt.Sprintf("%s: missing key %q (want %s)", path, w.keys[i], w.vals[i].show())
				case !wantHas:
					return fmt.Sprintf("%s: unexpected key %q (got %s)", path, g.keys[i], g.vals[i].show())
				default:
					if d := diffNodes(childPath(path, w.keys[i]), w.vals[i], g.vals[at]); d != "" {
						return d + fmt.Sprintf(" (also: key order differs in %s: want %s, got %s)", path, keyList(w.keys), keyList(g.keys))
					}
					return fmt.Sprintf("%s: key order differs: want %s, got %s", path, keyList(w.keys), keyList(g.keys))
				}
			}
			if d := diffNodes(childPath(path, w.keys[i]), w.vals[i], g.vals[i]); d != "" {
				return d
			}
		}
	case 'a':
		for i := 0; i < len(w.vals) && i < len(g.vals); i++ {
			if d := diffNodes(fmt.Sprintf("%s[%d]", path, i), w.vals[i], g.vals[i]); d != "" {
				return d
			}
		}
		switch {
		case len(w.vals) > len(g.vals):
			return fmt.Sprintf("%s: want %d elements, got %d; first missing is [%d] = %s", path, len(w.vals), len(g.vals), len(g.vals), w.vals[len(g.vals)].show())
		case len(w.vals) < len(g.vals):
			return fmt.Sprintf("%s: want %d elements, got %d; first extra is [%d] = %s", path, len(w.vals), len(g.vals), len(w.vals), g.vals[len(w.vals)].show())
		}
	case 's':
		if w.text != g.text {
			return fmt.Sprintf("%s: %s", path, stringDiff(w.text, g.text))
		}
	default:
		if w.text != g.text {
			return fmt.Sprintf("%s: want %s, got %s", path, w.text, g.text)
		}
	}
	return ""
}

func indexOf(list []string, s string) (int, bool) {
	for i, v := range list {
		if v == s {
			return i, true
		}
	}
	return -1, false
}

func keyList(keys []string) string { return "[" + strings.Join(keys, " ") + "]" }

func childPath(path, key string) string {
	for _, r := range key {
		if !(r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return path + "[" + strconv.Quote(key) + "]"
		}
	}
	if key == "" {
		return path + `[""]`
	}
	return path + "." + key
}

// stringDiff shows two strings whole when they are short, otherwise the part around the first
// character that differs.
func stringDiff(want, got string) string {
	if len(want) <= diffValueLimit && len(got) <= diffValueLimit {
		return fmt.Sprintf("want %s, got %s", strconv.Quote(want), strconv.Quote(got))
	}
	at := commonPrefix(want, got)
	return fmt.Sprintf("strings differ at byte %d: want %s, got %s", at, around(want, at), around(got, at))
}

func byteDiff(want, got string) string {
	at := commonPrefix(want, got)
	return fmt.Sprintf("first difference at byte %d: want %s, got %s", at, around(want, at), around(got, at))
}

func commonPrefix(a, b string) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	// Step back to a character boundary so the excerpt does not start inside a UTF-8 sequence
	for i > 0 && i < len(a) && !utf8.RuneStart(a[i]) {
		i--
	}
	return i
}

// around quotes up to 40 bytes before and 60 bytes after position at, marking cuts with "…".
func around(s string, at int) string {
	start, end := max(at-40, 0), min(at+60, len(s))
	for start > 0 && !utf8.RuneStart(s[start]) {
		start--
	}
	for end < len(s) && !utf8.RuneStart(s[end]) {
		end++
	}
	var b bytes.Buffer
	if start > 0 {
		b.WriteString("…")
	}
	b.WriteString(s[start:end])
	if end < len(s) {
		b.WriteString("…")
	}
	if at >= len(s) {
		return strconv.Quote(b.String()) + " (ends here)"
	}
	return strconv.Quote(b.String())
}
