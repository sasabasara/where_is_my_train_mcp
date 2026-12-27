package server

import (
	"encoding/json"
	"strings"
	"testing"

	"whereismytrain/internal/env"
	"whereismytrain/internal/jsx"
)

// testdata/ts-logging.json holds what the reference server's logging functions
// wrote for a set of inputs (see testdata/record-ts-logging.mjs and
// exchange_test.go).
type loggingGolden struct {
	ToolResults []struct {
		Text string `json:"text"`
		Line string `json:"line"`
	} `json:"toolResults"`
	ToolCalls []struct {
		Tool string          `json:"tool"`
		Args json.RawMessage `json:"args"`
		Line string          `json:"line"`
	} `json:"toolCalls"`
	ClientTypes []struct {
		UserAgent  *string `json:"userAgent"`
		ClientType string  `json:"clientType"`
	} `json:"clientTypes"`
	Redactions []struct {
		Tool   json.RawMessage `json:"tool"`
		Args   json.RawMessage `json:"args"`
		Result json.RawMessage `json:"result"`
	} `json:"redactions"`
}

func loggingApp() (*app, *lockedBuffer) {
	out := &lockedBuffer{}
	return newApp(Deps{Env: &env.Env{Log: env.NewLogger(out, out)}}), out
}

func TestToolResultLinesMatchTypeScript(t *testing.T) {
	var golden loggingGolden
	readGolden(t, "ts-logging.json", &golden)
	if len(golden.ToolResults) < 60 {
		t.Fatalf("only %d cases", len(golden.ToolResults))
	}
	a, out := loggingApp()
	for _, c := range golden.ToolResults {
		out.Reset()
		a.logToolResult("some_tool", c.Text)
		if got := strings.TrimSuffix(out.String(), "\n"); got != c.Line {
			t.Errorf("result %s:\n got %q\nwant %q", truncate(c.Text, 120), got, c.Line)
		}
	}
}

func TestToolCallLinesMatchTypeScript(t *testing.T) {
	var golden loggingGolden
	readGolden(t, "ts-logging.json", &golden)
	if len(golden.ToolCalls) < 10 {
		t.Fatalf("only %d cases", len(golden.ToolCalls))
	}
	a, out := loggingApp()
	for _, c := range golden.ToolCalls {
		args, err := parseJS(c.Args)
		if err != nil {
			t.Fatal(err)
		}
		out.Reset()
		a.logToolCall(c.Tool, args.(*jsx.Object))
		if got := strings.TrimSuffix(out.String(), "\n"); got != c.Line {
			t.Errorf("call %s %s:\n got %q\nwant %q", c.Tool, c.Args, got, c.Line)
		}
	}
}

func TestClientTypesMatchTypeScript(t *testing.T) {
	var golden loggingGolden
	readGolden(t, "ts-logging.json", &golden)
	if len(golden.ClientTypes) < 10 {
		t.Fatalf("only %d cases", len(golden.ClientTypes))
	}
	for _, c := range golden.ClientTypes {
		userAgent := ""
		if c.UserAgent != nil {
			userAgent = *c.UserAgent
		}
		if got := detectClientType(userAgent); got != c.ClientType {
			t.Errorf("detectClientType(%q) = %q, want %q", userAgent, got, c.ClientType)
		}
	}
}

func TestRedactionMatchesTypeScript(t *testing.T) {
	var golden loggingGolden
	readGolden(t, "ts-logging.json", &golden)
	if len(golden.Redactions) < 10 {
		t.Fatalf("only %d cases", len(golden.Redactions))
	}
	for _, c := range golden.Redactions {
		tool, err1 := parseJS(c.Tool)
		args, err2 := parseJS(c.Args)
		want, err3 := parseJS(c.Result)
		if err1 != nil || err2 != nil || err3 != nil {
			t.Fatal(err1, err2, err3)
		}
		got := "null"
		if safe := redactToolArgs(tool, args); safe != nil {
			got = string(jsStringify(safe))
		}
		if got != string(jsStringify(want)) {
			t.Errorf("redactToolArgs(%s, %s) = %s, want %s", c.Tool, c.Args, got, jsStringify(want))
		}
		// The argument is not changed.
		if after := string(jsStringify(args)); after != string(jsStringify(mustParseJS(t, c.Args))) {
			t.Errorf("redactToolArgs changed its argument to %s", after)
		}
	}
}

func mustParseJS(t *testing.T, raw []byte) any {
	t.Helper()
	v, err := parseJS(raw)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// ---- argument validation ----

func schemaOf(t *testing.T, tool string) *inputSchema {
	t.Helper()
	for _, def := range protocol.Tools {
		if def.Name == tool {
			return def.input
		}
	}
	t.Fatalf("no tool %s", tool)
	return nil
}

func TestEveryInputSchemaIsUnderstood(t *testing.T) {
	// Each property of each published schema is one the validator checks.
	wantProps := map[string]string{
		"find_station":                  "query!",
		"next_trains":                   "station stop_id direction limit line to to_stop_id",
		"service_status":                "line",
		"subway_alerts":                 "line active_only category severity",
		"station_transfers":             "station stop_id line",
		"nearest_station":               "lat lon limit radius accessible_only service_filter",
		"service_disruptions":           "line location severity",
		"elevator_and_escalator_status": "station equipment_type ada_only outage_type",
	}
	if len(protocol.Tools) != len(wantProps) {
		t.Fatalf("%d tools", len(protocol.Tools))
	}
	for _, def := range protocol.Tools {
		var names []string
		for _, p := range def.input.props {
			name := p.name
			if p.required {
				name += "!"
			}
			names = append(names, name)
		}
		if got := strings.Join(names, " "); got != wantProps[def.Name] {
			t.Errorf("%s: properties %q, want %q", def.Name, got, wantProps[def.Name])
		}
	}
	// The limits the validator enforces are the published ones.
	next := schemaOf(t, "next_trains")
	if next.props[5].maxLength != 100 || next.props[6].maxLength != 10 || next.props[0].maxLength != -1 {
		t.Errorf("next_trains length limits: to=%d to_stop_id=%d station=%d", next.props[5].maxLength, next.props[6].maxLength, next.props[0].maxLength)
	}
	near := schemaOf(t, "nearest_station")
	if *near.props[0].min != -90 || *near.props[0].max != 90 || *near.props[1].min != -180 || *near.props[1].max != 180 || near.props[2].min != nil {
		t.Errorf("nearest_station bounds: %+v %+v", near.props[0], near.props[1])
	}
	if got := strings.Join(schemaOf(t, "subway_alerts").props[2].enum, ","); got != "ALL,DELAYS,SUSPENSIONS,REROUTES,PLANNED_WORK,STATION_NOTICES,OTHER" {
		t.Errorf("category enum: %s", got)
	}
}

func TestCompileInputSchemaRefusesUnknownKeywords(t *testing.T) {
	for _, schema := range []string{
		`[]`,
		`{"type":"array"}`,
		`{"type":"object","additionalProperties":true}`,
		`{"type":"object","patternProperties":{}}`,
		`{"type":"object","properties":{"a":{"type":"integer"}}}`,
		`{"type":"object","properties":{"a":{"type":"string","pattern":"x"}}}`,
		`{"type":"object","properties":{"a":{"type":"string","minLength":1}}}`,
		`{"type":"object","properties":{"a":{"type":"number","maxLength":3}}}`,
		`{"type":"object","properties":{"a":{"type":"string","minimum":3}}}`,
		`{"type":"object","properties":{"a":{"type":"string","enum":[1]}}}`,
		`{"type":"object","properties":{"a":{"type":"array"}}}`,
		`{"type":"object","properties":{"a":{"type":"array","items":{"type":"number"}}}}`,
		`{"type":"object","properties":{"a":{"type":["string","null"]}}}`,
		`{"type":"object","properties":{"a":{"type":"string"}},"required":["b"]}`,
	} {
		if _, err := compileInputSchema([]byte(schema)); err == nil {
			t.Errorf("%s: compiled", schema)
		}
	}
	if _, err := compileInputSchema([]byte(`{"type":"object","properties":{},"additionalProperties":false,"$schema":"http://json-schema.org/draft-07/schema#"}`)); err != nil {
		t.Errorf("empty schema: %v", err)
	}
}

func TestValidateArguments(t *testing.T) {
	long := func(n int) string { return strings.Repeat("é", n) } // é is one UTF-16 unit
	cases := []struct {
		tool, args string
		accepted   string // the arguments handed to the tool; or
		problems   string // the problems, one per line
	}{
		// Accepted: known keys in schema order, values untouched.
		{"find_station", `{"query":"union sq"}`, `{"query":"union sq"}`, ""},
		{"find_station", `{"query":""}`, `{"query":""}`, ""},
		{"next_trains", `{}`, `{}`, ""},
		{"next_trains", `{"to_stop_id":"A27","line":"A","limit":10,"direction":"uptown","stop_id":"635N","station":"x","to":"y"}`,
			`{"station":"x","stop_id":"635N","direction":"uptown","limit":10,"line":"A","to":"y","to_stop_id":"A27"}`, ""},
		{"next_trains", `{"limit":2.5}`, `{"limit":2.5}`, ""},
		{"next_trains", `{"limit":-1e3}`, `{"limit":-1000}`, ""},
		{"next_trains", `{"to":"` + long(100) + `","to_stop_id":"` + long(10) + `"}`, `{"to":"` + long(100) + `","to_stop_id":"` + long(10) + `"}`, ""},
		{"next_trains", `{"to":"` + strings.Repeat("🚇", 50) + `"}`, `{"to":"` + strings.Repeat("🚇", 50) + `"}`, ""}, // 100 UTF-16 units
		{"nearest_station", `{"lat":90,"lon":-180}`, `{"lat":90,"lon":-180}`, ""},
		{"nearest_station", `{"lat":-90.0,"lon":180.0,"service_filter":[],"accessible_only":false}`, `{"lat":-90,"lon":180,"accessible_only":false,"service_filter":[]}`, ""},
		{"nearest_station", `{"service_filter":["A","7",""]}`, `{"service_filter":["A","7",""]}`, ""},
		{"subway_alerts", `{"severity":"ALL","category":"OTHER","active_only":true}`, `{"active_only":true,"category":"OTHER","severity":"ALL"}`, ""},
		// Unknown keys are dropped, whatever they hold; a repeated key counts once (the last value).
		{"service_status", `{"bogus":[1,{"a":null}],"line":"L","Line":"7"}`, `{"line":"L"}`, ""},
		{"service_status", `{"line":"L","line":"7"}`, `{"line":"7"}`, ""},
		{"service_status", `{"__proto__":{"line":"L"},"constructor":1}`, `{}`, ""},

		// Refused.
		{"find_station", `{}`, "", "Required at query"},
		{"find_station", `{"query":null}`, "", "Expected string, received null at query"},
		{"find_station", `{"query":7}`, "", "Expected string, received number at query"},
		{"find_station", `{"query":true}`, "", "Expected string, received boolean at query"},
		{"find_station", `{"query":["a"]}`, "", "Expected string, received array at query"},
		{"find_station", `{"query":{"a":1}}`, "", "Expected string, received object at query"},
		{"next_trains", `{"limit":"3"}`, "", "Expected number, received string at limit"},
		{"next_trains", `{"limit":null}`, "", "Expected number, received null at limit"},
		{"next_trains", `{"limit":1e999}`, "", "Number must be finite at limit"},
		{"next_trains", `{"to":"` + long(101) + `"}`, "", "String must contain at most 100 character(s) at to"},
		{"next_trains", `{"to":"` + strings.Repeat("🚇", 51) + `"}`, "", "String must contain at most 100 character(s) at to"},
		{"next_trains", `{"to_stop_id":"12345678901"}`, "", "String must contain at most 10 character(s) at to_stop_id"},
		{"nearest_station", `{"lat":90.0001,"lon":0}`, "", "Number must be less than or equal to 90 at lat"},
		{"nearest_station", `{"lat":-90.0001,"lon":0}`, "", "Number must be greater than or equal to -90 at lat"},
		{"nearest_station", `{"lat":0,"lon":180.5}`, "", "Number must be less than or equal to 180 at lon"},
		{"nearest_station", `{"lat":0,"lon":-181}`, "", "Number must be greater than or equal to -180 at lon"},
		{"nearest_station", `{"accessible_only":"true"}`, "", "Expected boolean, received string at accessible_only"},
		{"nearest_station", `{"accessible_only":1}`, "", "Expected boolean, received number at accessible_only"},
		{"nearest_station", `{"service_filter":"A"}`, "", "Expected array, received string at service_filter"},
		{"nearest_station", `{"service_filter":{"0":"A"}}`, "", "Expected array, received object at service_filter"},
		{"nearest_station", `{"service_filter":["A",7,null,["x"]]}`, "",
			"Expected string, received number at service_filter[1]\nExpected string, received null at service_filter[2]\nExpected string, received array at service_filter[3]"},
		{"subway_alerts", `{"severity":"major"}`, "", "Invalid enum value. Expected 'ALL' | 'CRITICAL' | 'MAJOR' | 'MINOR' | 'PLANNED' at severity"},
		{"subway_alerts", `{"severity":null}`, "", "Expected 'ALL' | 'CRITICAL' | 'MAJOR' | 'MINOR' | 'PLANNED', received null at severity"},
		{"elevator_and_escalator_status", `{"equipment_type":"lift","outage_type":"now"}`, "",
			"Invalid enum value. Expected 'elevator' | 'escalator' | 'all' at equipment_type\nInvalid enum value. Expected 'current' | 'upcoming' | 'all' at outage_type"},
		// Problems come in schema order, whatever the order of the arguments.
		{"nearest_station", `{"radius":"far","limit":"3","lon":500,"lat":"x"}`, "",
			"Expected number, received string at lat\nNumber must be less than or equal to 180 at lon\nExpected number, received string at limit\nExpected number, received string at radius"},
		// At most five are listed.
		{"nearest_station", `{"lat":"a","lon":"b","limit":"c","radius":"d","accessible_only":"e","service_filter":"f"}`, "",
			"Expected number, received string at lat\nExpected number, received string at lon\nExpected number, received string at limit\nExpected number, received string at radius\nExpected boolean, received string at accessible_only\n(and 1 more)"},
		{"nearest_station", `{"service_filter":[1,2,3,4,5,6,7,8]}`, "",
			"Expected string, received number at service_filter[0]\nExpected string, received number at service_filter[1]\nExpected string, received number at service_filter[2]\nExpected string, received number at service_filter[3]\nExpected string, received number at service_filter[4]\n(and 3 more)"},
	}
	for _, c := range cases {
		args := mustParseJS(t, []byte(c.args)).(*jsx.Object)
		accepted, issues := schemaOf(t, c.tool).validate(args)
		switch {
		case c.problems != "":
			if issues == nil || issues.text() != c.problems || accepted != nil {
				got := "accepted"
				if issues != nil {
					got = issues.text()
				}
				t.Errorf("%s %s:\n got %q\nwant %q", c.tool, truncate(c.args, 100), got, c.problems)
			}
		case issues != nil:
			t.Errorf("%s %s: refused: %s", c.tool, truncate(c.args, 100), issues.text())
		default:
			if got := string(jsStringify(accepted)); got != c.accepted {
				t.Errorf("%s %s:\n got %s\nwant %s", c.tool, truncate(c.args, 100), got, c.accepted)
			}
		}
	}
}
