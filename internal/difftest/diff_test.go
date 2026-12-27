package difftest

import (
	"strconv"
	"strings"
	"testing"
)

func TestFirstDiff(t *testing.T) {
	long := strings.Repeat("a", 300)
	for _, tc := range []struct {
		name, want, got, report string
	}{
		{"identical", `{"a":1}`, `{"a":1}`, ""},
		{"number", `{"data":{"arrivals":[{"minutesAway":2},{"minutesAway":5}]}}`, `{"data":{"arrivals":[{"minutesAway":2},{"minutesAway":6}]}}`,
			`$.data.arrivals[1].minutesAway: want 5, got 6`},
		{"string", `{"message":"Found 5"}`, `{"message":"Found 4"}`, `$.message: want "Found 5", got "Found 4"`},
		{"type", `{"data":null}`, `{"data":{}}`, `$.data: want null, got {}`},
		{"bool", `{"confirmed":true}`, `{"confirmed":false}`, `$.confirmed: want true, got false`},
		{"missing key", `{"a":1,"b":2}`, `{"a":1}`, `$: missing key "b" (want 2)`},
		{"missing key in the middle", `{"a":1,"b":2,"c":3}`, `{"a":1,"c":3}`, `$: missing key "b" (want 2)`},
		{"unexpected key", `{"a":1}`, `{"a":1,"isError":true}`, `$: unexpected key "isError" (got true)`},
		{"unexpected key in the middle", `{"a":1,"c":3}`, `{"a":1,"b":2,"c":3}`, `$: unexpected key "b" (got 2)`},
		{"key order", `{"a":1,"b":2}`, `{"b":2,"a":1}`, `$: key order differs: want [a b], got [b a]`},
		{"key order and value", `{"a":1,"b":2}`, `{"b":2,"a":3}`, `$.a: want 1, got 3 (also: key order differs in $: want [a b], got [b a])`},
		{"array shorter", `{"x":[1,2,3]}`, `{"x":[1,2]}`, `$.x: want 3 elements, got 2; first missing is [2] = 3`},
		{"array longer", `{"x":[1]}`, `{"x":[1,{"y":2}]}`, `$.x: want 1 elements, got 2; first extra is [1] = {"y":2}`},
		{"first difference in document order", `{"a":[1,2],"b":"x"}`, `{"a":[1,3],"b":"y"}`, `$.a[1]: want 2, got 3`},
		{"number spelling", `{"t":1798310302865}`, `{"t":1.798310302865e12}`, `$.t: want 1798310302865, got 1.798310302865e12`},
		{"number spelling 2", `{"lat":40.75}`, `{"lat":40.750}`, `$.lat: want 40.75, got 40.750`},
		{"odd key", `{"a b":{"":1}}`, `{"a b":{"":2}}`, `$["a b"][""]: want 1, got 2`},
		{"escaping only", `{"s":"a\u2028b"}`, "{\"s\":\"a\u2028b\"}",
			`the JSON values are equal but the text is not (escaping, number spelling or whitespace); first difference at byte 7: want "{\"s\":\"a\\u2028b\"}", got "{\"s\":\"a\u2028b\"}"`},
		{"whitespace only", `{"a":1}`, `{"a": 1}`,
			`the JSON values are equal but the text is not (escaping, number spelling or whitespace); first difference at byte 5: want "{\"a\":1}", got "{\"a\": 1}"`},
		{"long strings", `{"d":"` + long + `X tail"}`, `{"d":"` + long + `Y tail"}`,
			`$.d: strings differ at byte 300: want "…` + strings.Repeat("a", 40) + `X tail", got "…` + strings.Repeat("a", 40) + `Y tail"`},
		{"long string cut short", `{"d":"` + long + `"}`, `{"d":"` + long[:200] + `"}`,
			`$.d: strings differ at byte 200: want "…` + strings.Repeat("a", 100) + `…", got "…` + strings.Repeat("a", 40) + `" (ends here)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FirstDiff(tc.want, tc.got); got != tc.report {
				t.Errorf("FirstDiff:\n got  %s\n want %s", got, tc.report)
			}
		})
	}
}

// Text that is not JSON at all (the MCP layer's plain "temporarily unavailable" line, a cut-off
// answer) is reported as such, with the text. The parser's own wording is not pinned down.
func TestFirstDiffNotJSON(t *testing.T) {
	for _, got := range []string{`Service temporarily unavailable`, `{"a":[1,`, ``, `{"a":1}{"b":2}`} {
		report := FirstDiff(`{"a":[1,2]}`, got)
		if !strings.HasPrefix(report, "got text is not JSON (") || !strings.HasSuffix(report, "): "+strconv.Quote(got)) {
			t.Errorf("FirstDiff(valid, %q) = %s", got, report)
		}
	}
	if report := FirstDiff(`not json`, `neither`); !strings.HasPrefix(report, "neither text is JSON; first difference at byte 1: ") {
		t.Errorf("FirstDiff of two non-JSON texts = %s", report)
	}
}

// A report never carries a whole payload, however large the differing value.
func TestFirstDiffIsShort(t *testing.T) {
	big := `{"data":{"arrivals":[` + strings.Repeat(`{"line":"1","destination":"South Ferry","minutesAway":3},`, 400) + `{}]}}`
	for _, got := range []string{`{"data":null}`, `{"data":{"arrivals":[]}}`, `{"data":{"arrivals":{}}}`, `[]`, strings.Replace(big, "South", "North", 1)} {
		if report := FirstDiff(big, got); len(report) > 700 || report == "" {
			t.Errorf("report of %d bytes for got=%s", len(report), clip(got, 60))
		}
	}
}
