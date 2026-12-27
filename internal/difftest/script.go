package difftest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Step is one line of a script (testdata/scripts/*.jsonl[.gz]).
//
//	{"op":"corpus","name":"A"}        upstream now answers from corpus A; the first one sets the clock
//	{"op":"advance","ms":31000}       move the clock forward, firing timers that come due
//	{"op":"call","tool":"next_trains","args":{...},"tag":"nt.to.ids","valid":false}
//	{"op":"logs"}                     compare what was logged since the previous logs step
//	{"op":"note","text":"..."}        a comment
type Step struct {
	Op   string          `json:"op"`
	Name string          `json:"name,omitempty"`
	Ms   int64           `json:"ms,omitempty"`
	Tool string          `json:"tool,omitempty"`
	Args json.RawMessage `json:"args,omitempty"`
	// Tag says what a generated call is meant to exercise ("nt.direction", "edge.null_field", ...).
	Tag string `json:"tag,omitempty"`
	// Valid is false when the MCP input schema of the reference server rejects Args, so the call
	// can never reach a handler through MCP. Absent means valid.
	Valid *bool  `json:"valid,omitempty"`
	Text  string `json:"text,omitempty"`
}

// SchemaValid reports whether the call's arguments pass the server's MCP input schema.
func (s Step) SchemaValid() bool { return s.Valid == nil || *s.Valid }

// ExpectedLog is one console line the reference server wrote: stream is the console method
// ("log", "info", "warn", "error", "debug").
type ExpectedLog struct {
	Stream string `json:"stream"`
	Text   string `json:"text"`
}

// Expected is what the reference server did at one step (testdata/expected/*.jsonl.gz, one line
// per script step, same order).
type Expected struct {
	I    int    `json:"i"`
	Op   string `json:"op"`
	Tool string `json:"tool,omitempty"`
	// Text is content[0].text exactly as the handler returned it; nil when the handler threw.
	Text    *string `json:"text,omitempty"`
	IsError bool    `json:"isError,omitempty"`
	// Threw is the error message when the handler failed (the MCP layer then answers with the
	// tool's generic "temporarily unavailable" text).
	Threw *string `json:"threw,omitempty"`
	// Now is the clock in Unix ms after a corpus or advance step.
	Now int64 `json:"now,omitempty"`
	// Fetched lists the upstream requests made during the step (corpus keys, sorted).
	Fetched     []string      `json:"fetched,omitempty"`
	TimersFired int           `json:"timersFired,omitempty"`
	Lines       []ExpectedLog `json:"lines,omitempty"`
}

// ReadJSONL reads a file of JSON lines into values of type T. A name ending in .gz is gunzipped.
func ReadJSONL[T any](path string) ([]T, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(path, ".gz") {
		if raw, err = gunzip(raw); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	var out []T
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for line := 1; scanner.Scan(); line++ {
		if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
			continue
		}
		var v T
		if err := json.Unmarshal(scanner.Bytes(), &v); err != nil {
			return nil, fmt.Errorf("%s: line %d: %w", path, line, err)
		}
		out = append(out, v)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return out, nil
}

// Case is a script together with the reference server's answers to it.
type Case struct {
	Name     string
	Steps    []Step
	Expected []Expected
}

// Calls counts the call steps.
func (c *Case) Calls() int {
	n := 0
	for _, s := range c.Steps {
		if s.Op == "call" {
			n++
		}
	}
	return n
}

// CaseNames lists the scripts under dir/scripts, sorted, without extension.
func CaseNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(dir, "scripts"))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		switch {
		case strings.HasSuffix(name, ".jsonl.gz"):
			names = append(names, strings.TrimSuffix(name, ".jsonl.gz"))
		case strings.HasSuffix(name, ".jsonl"):
			names = append(names, strings.TrimSuffix(name, ".jsonl"))
		}
	}
	sort.Strings(names)
	return names, nil
}

// LoadCase reads dir/scripts/<name>.jsonl[.gz] and dir/expected/<name>.jsonl.gz and checks that
// they line up step by step.
func LoadCase(dir, name string) (*Case, error) {
	scriptPath := filepath.Join(dir, "scripts", name+".jsonl")
	if _, err := os.Stat(scriptPath); err != nil {
		scriptPath += ".gz"
	}
	steps, err := ReadJSONL[Step](scriptPath)
	if err != nil {
		return nil, err
	}
	expectedPath := filepath.Join(dir, "expected", name+".jsonl.gz")
	expected, err := ReadJSONL[Expected](expectedPath)
	if err != nil {
		return nil, fmt.Errorf("%w (script %s needs the expected answers generated with it; see the package documentation)", err, name)
	}
	if len(steps) != len(expected) {
		return nil, fmt.Errorf("%s: %d steps but %d expected lines (the files under testdata/scripts and testdata/expected were generated together and must match; see the package documentation)", name, len(steps), len(expected))
	}
	for i, step := range steps {
		exp := expected[i]
		if exp.I != i || exp.Op != step.Op || (step.Op == "call" && exp.Tool != step.Tool) {
			return nil, fmt.Errorf("%s: step %d is %s %s but expected line is %d %s %s (the files under testdata/scripts and testdata/expected were generated together and must match; see the package documentation)",
				name, i, step.Op, step.Tool, exp.I, exp.Op, exp.Tool)
		}
		if step.Op == "call" && (exp.Text == nil) == (exp.Threw == nil) {
			return nil, fmt.Errorf("%s: step %d: expected line needs exactly one of text and threw", name, i)
		}
	}
	return &Case{Name: name, Steps: steps, Expected: expected}, nil
}
