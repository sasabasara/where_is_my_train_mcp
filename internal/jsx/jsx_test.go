package jsx

import (
	"math"
	"regexp"
	"testing"
	"time"
)

// Expected strings below were produced by Node's JSON.stringify / String methods.
func TestMarshalMatchesJSONStringify(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{"a<b>&c", `"a<b>&c"`},
		{"line\u2028sep\u2029x", "\"line\u2028sep\u2029x\""},
		{`back\u2028slash`, `"back\\u2028slash"`},
		{"tab\tnl\nq\"", `"tab\tnl\nq\""`},
		{"é–😀", `"é–😀"`},
		{5.0, `5`},
		{0.1, `0.1`},
		{1e21, `1e+21`},
		{1e-7, `1e-7`},
		{40.75529, `40.75529`},
		{-73.987495, `-73.987495`},
		{[]any{1, "x", nil, true}, `[1,"x",null,true]`},
		{[]string{}, `[]`},
	}
	for _, c := range cases {
		got, err := Marshal(c.in)
		if err != nil {
			t.Fatalf("Marshal(%v): %v", c.in, err)
		}
		if string(got) != c.want {
			t.Errorf("Marshal(%v) = %s, want %s", c.in, got, c.want)
		}
	}
}

func TestObjectKeyOrder(t *testing.T) {
	o := NewObject().Set("N", 3).Set("7", 1).Set("A", 2).Set("1", 9).Set("06", 4).Set("N", 5)
	o.Set("gone", Undefined)
	got := string(MustMarshal(o))
	// Node: JSON.stringify({N:5,"7":1,A:2,"1":9,"06":4,gone:undefined})
	want := `{"1":9,"7":1,"N":5,"A":2,"06":4}`
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	o.Delete("A")
	if o.Has("A") || o.Len() != 5 {
		t.Errorf("delete failed: %v", o.Keys())
	}
	var nilObj *Object
	if string(MustMarshal(nilObj)) != "null" {
		t.Errorf("nil object should marshal as null")
	}
}

func TestOMapAndOSet(t *testing.T) {
	m := NewOMap[string, int]()
	m.Set("b", 1)
	m.Set("a", 2)
	m.Set("b", 3)
	if k := m.Keys(); len(k) != 2 || k[0] != "b" || k[1] != "a" {
		t.Errorf("keys = %v", k)
	}
	if v := m.Values(); v[0] != 3 || v[1] != 2 {
		t.Errorf("values = %v", v)
	}
	m.Delete("b")
	if m.Has("b") || m.Len() != 1 || m.GetOr("b", 7) != 7 {
		t.Errorf("delete failed")
	}
	if u := Unique([]string{"x", "y", "x", "z", "y"}); len(u) != 3 || u[0] != "x" || u[1] != "y" || u[2] != "z" {
		t.Errorf("unique = %v", u)
	}
}

func TestRound(t *testing.T) {
	cases := map[float64]float64{2.5: 3, -2.5: -2, 0.49999999999999994: 0, -0.2: 0, 1.4: 1, -1.6: -2, 3: 3}
	for in, want := range cases {
		if got := Round(in); got != want {
			t.Errorf("Round(%v) = %v, want %v", in, got, want)
		}
	}
	if !math.IsNaN(Round(math.NaN())) {
		t.Errorf("Round(NaN) should be NaN")
	}
}

func TestNumStr(t *testing.T) {
	cases := map[float64]string{0: "0", 5: "5", 2.5: "2.5", -3: "-3", 1e21: "1e+21", 123456789: "123456789"}
	for in, want := range cases {
		if got := NumStr(in); got != want {
			t.Errorf("NumStr(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestTrimAndSpace(t *testing.T) {
	if got := Trim("\u00a0\ufeff x y \u2003\n"); got != "x y" {
		t.Errorf("Trim = %q", got)
	}
	re := regexp.MustCompile("[" + Space + "]+")
	if got := re.ReplaceAllString("a\u00a0\u2009b\tc", "_"); got != "a_b_c" {
		t.Errorf("Space class = %q", got)
	}
}

func TestLenAndSlice(t *testing.T) {
	s := "ab–😀cd" // en dash is 1 unit, the emoji is 2
	if Len(s) != 7 {
		t.Errorf("Len = %d", Len(s))
	}
	cases := []struct {
		start, end int
		want       string
	}{
		{0, 3, "ab–"}, {3, 5, "😀"}, {5, math.MaxInt, "cd"}, {-2, math.MaxInt, "cd"}, {0, -2, "ab–😀"}, {4, 2, ""}, {0, 300, s},
	}
	for _, c := range cases {
		if got := Slice(s, c.start, c.end); got != c.want {
			t.Errorf("Slice(%d,%d) = %q, want %q", c.start, c.end, got, c.want)
		}
	}
	if Slice("hello", 1, 3) != "el" {
		t.Errorf("ascii slice failed")
	}
}

func TestISOString(t *testing.T) {
	ts := time.UnixMilli(1798300000123)
	// Node: new Date(1798300000123).toISOString()
	if got := ISOString(ts); got != "2026-12-26T15:46:40.123Z" {
		t.Errorf("ISOString = %s", got)
	}
}
