package feeds

import (
	"encoding/json"
	"math"
	"testing"

	"whereismytrain/internal/jsx"
)

// The expected results in this file were produced by Node (v26) for the same
// inputs: typeof, truthiness, Number(), String() and JSON.stringify.

func TestValue(t *testing.T) {
	var row struct {
		Absent Value `json:"absent"`
		Null   Value `json:"null"`
		Empty  Value `json:"empty"`
		Text   Value `json:"text"`
		Digits Value `json:"digits"`
		Number Value `json:"number"`
		Zero   Value `json:"zero"`
		True   Value `json:"true"`
		False  Value `json:"false"`
		Object Value `json:"object"`
		Array  Value `json:"array"`
		List   Value `json:"list"`
	}
	const input = `{"null":null,"empty":"","text":"125 St","digits":"1790208715","number":1790208715,
		"zero":0,"true":true,"false":false,"object":{"b": 1, "a": [2]},"array":[],"list":[1,null,"x"]}`
	if err := json.Unmarshal([]byte(input), &row); err != nil {
		t.Fatal(err)
	}
	nan := math.NaN()
	cases := []struct {
		name     string
		v        Value
		defined  bool    // x !== undefined
		nullish  bool    // x == null
		truthy   bool    // !!x
		isString bool    // typeof x === 'string'
		number   float64 // Number(x)
		str      string  // String(x)
		json     string  // JSON.stringify({ x }), which drops undefined
	}{
		{"absent", row.Absent, false, true, false, false, nan, "undefined", `{}`},
		{"null", row.Null, true, true, false, false, 0, "null", `{"x":null}`},
		{"empty", row.Empty, true, false, false, true, 0, "", `{"x":""}`},
		{"text", row.Text, true, false, true, true, nan, "125 St", `{"x":"125 St"}`},
		{"digits", row.Digits, true, false, true, true, 1790208715, "1790208715", `{"x":"1790208715"}`},
		{"number", row.Number, true, false, true, false, 1790208715, "1790208715", `{"x":1790208715}`},
		{"zero", row.Zero, true, false, false, false, 0, "0", `{"x":0}`},
		{"true", row.True, true, false, true, false, 1, "true", `{"x":true}`},
		{"false", row.False, true, false, false, false, 0, "false", `{"x":false}`},
		{"object", row.Object, true, false, true, false, nan, "[object Object]", `{"x":{"b":1,"a":[2]}}`},
		{"array", row.Array, true, false, true, false, 0, "", `{"x":[]}`},
		{"list", row.List, true, false, true, false, nan, "1,,x", `{"x":[1,null,"x"]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.v.Defined() != c.defined || c.v.Nullish() != c.nullish || c.v.IsNull() != (c.defined && c.nullish) {
				t.Errorf("Defined = %v, Nullish = %v, IsNull = %v", c.v.Defined(), c.v.Nullish(), c.v.IsNull())
			}
			if c.v.Truthy() != c.truthy {
				t.Errorf("Truthy = %v, want %v", c.v.Truthy(), c.truthy)
			}
			if s, ok := c.v.Str(); ok != c.isString || (ok && s != c.str) {
				t.Errorf("Str = %q, %v", s, ok)
			}
			if got := c.v.Number(); got != c.number && !(math.IsNaN(got) && math.IsNaN(c.number)) {
				t.Errorf("Number = %v, want %v", got, c.number)
			}
			if got := c.v.String(); got != c.str {
				t.Errorf("String = %q, want %q", got, c.str)
			}
			if got := string(jsx.MustMarshal(jsx.NewObject().Set("x", c.v.JS()))); got != c.json {
				t.Errorf("in tool output: %s, want %s", got, c.json)
			}
		})
	}

	if !row.Text.Is("125 St") || row.Text.Is("125 st") || row.Digits.Is("") || row.Number.Is("1790208715") || row.Absent.Is("") {
		t.Error("Is is a strict comparison with a string")
	}
	if v := StringValue("Y"); !v.Is("Y") || !v.Truthy() {
		t.Error("StringValue")
	}
	if v := NumberValue(2); v.Number() != 2 {
		t.Error("NumberValue")
	}
	// A Value written directly is JSON; an absent one can only be null there.
	if got := string(jsx.MustMarshal([]Value{row.Text, row.Absent, row.Number})); got != `["125 St",null,1790208715]` {
		t.Errorf("marshalled %s", got)
	}
	// In a struct, omitzero drops an absent Value, as JSON.stringify drops undefined.
	type output struct {
		Station Value `json:"station,omitzero"`
		Reason  Value `json:"reason,omitzero"`
	}
	if got := string(jsx.MustMarshal(output{Station: row.Null})); got != `{"station":null}` {
		t.Errorf("marshalled %s", got)
	}
	// Text is passed through as JSON.stringify writes it, not as it arrived.
	var text Value
	if err := json.Unmarshal([]byte(`"\u003cp\u003e caf\u00e9 \/ \u2028"`), &text); err != nil {
		t.Fatal(err)
	}
	if got := string(jsx.MustMarshal(text)); got != "\"<p> café / \u2028\"" {
		t.Errorf("marshalled %s", got)
	}
}

func TestStringToNumber(t *testing.T) {
	nan, inf := math.NaN(), math.Inf(1)
	cases := []struct {
		in   string
		want float64
	}{
		{"", 0}, {"  ", 0}, {"\t\n 26 \u00a0\ufeff", 26}, {"26", 26}, {"026", 26}, {"+26", 26}, {"-26", -26},
		{"1790208715", 1790208715}, {"1.5", 1.5}, {"1.", 1}, {".5", 0.5}, {"-.5", -0.5}, {"1e3", 1000}, {"1E-2", 0.01},
		{"1.5e+3", 1500}, {"Infinity", inf}, {"-Infinity", -inf}, {"+Infinity", inf},
		{"0x1A", 26}, {"0X1a", 26}, {"0o17", 15}, {"0b101", 5}, {"0xffffffffffffffffff", 4722366482869645213696},
		{"9007199254740993", 9007199254740992}, {"1e400", inf}, {"1e-400", 0},
		// Not numbers in JavaScript, though strconv.ParseFloat takes most of them.
		{"26a", nan}, {"a", nan}, {"MTASBWY", nan}, {"1 2", nan}, {"1,5", nan}, {".", nan}, {"e3", nan}, {"1e", nan},
		{"inf", nan}, {"infinity", nan}, {"INFINITY", nan}, {"nan", nan}, {"NaN", nan}, {"0x", nan}, {"0x1p3", nan},
		{"-0x1A", nan}, {"+0b1", nan}, {"1_000", nan}, {"0x_1", nan}, {"0o8", nan}, {"0b2", nan}, {"--1", nan}, {"1.2.3", nan},
		{"null", nan}, {"true", nan}, {"１", nan},
	}
	for _, c := range cases {
		if got := StringToNumber(c.in); got != c.want && !(math.IsNaN(got) && math.IsNaN(c.want)) {
			t.Errorf("StringToNumber(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}
