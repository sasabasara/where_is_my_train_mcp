package difftest

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"whereismytrain/internal/compat"
	"whereismytrain/internal/tools"
)

// Update is the new answer of one step, collected with Options.Update.
type Update struct {
	Step int
	Tool string
	// Text and IsError are the answer. Threw is set instead when Call returned an error.
	Text    string
	IsError bool
	Threw   *string
}

// answerUpdate returns what the Go server answered at step i, and whether that differs from the
// expected answer. Two failures are the same answer whatever their messages, as in a comparison.
func answerUpdate(i int, exp Expected, res tools.Result, err error) (Update, bool) {
	if err != nil {
		message := err.Error()
		return Update{Step: i, Tool: exp.Tool, Threw: &message}, exp.Threw == nil
	}
	changed := exp.Threw != nil || *exp.Text != res.Text || exp.IsError != res.IsError
	return Update{Step: i, Tool: exp.Tool, Text: res.Text, IsError: res.IsError}, changed
}

// expectedCall is a call line of an expected file, with every key such a line has, in file order.
type expectedCall struct {
	I       int             `json:"i"`
	Op      string          `json:"op"`
	Tool    string          `json:"tool"`
	Text    *string         `json:"text,omitempty"`
	IsError *bool           `json:"isError,omitempty"`
	Threw   *string         `json:"threw,omitempty"`
	Fetched json.RawMessage `json:"fetched,omitempty"`
}

// apply returns line, the expected line of the updated step, with its answer replaced.
func (u Update) apply(line []byte) ([]byte, error) {
	var call expectedCall
	if err := json.Unmarshal(line, &call); err != nil {
		return nil, err
	}
	if call.I != u.Step || call.Op != "call" || call.Tool != u.Tool {
		return nil, fmt.Errorf("the line is %d %s %s", call.I, call.Op, call.Tool)
	}
	// Everything but the answer has to survive the rewrite
	if same, err := compat.Marshal(call); err != nil || !bytes.Equal(same, line) {
		return nil, fmt.Errorf("the line has something that would be lost in rewriting it (%v)", err)
	}
	call.Text, call.IsError, call.Threw = &u.Text, &u.IsError, nil
	if u.Threw != nil {
		call.Text, call.IsError, call.Threw = nil, nil, u.Threw
	}
	return compat.Marshal(call)
}

// WriteUpdates puts the updates into dir/expected/<name>.jsonl.gz. All other lines keep their
// bytes, and without updates the file is not touched.
func WriteUpdates(dir, name string, updates []Update) error {
	if len(updates) == 0 {
		return nil
	}
	path := filepath.Join(dir, "expected", name+".jsonl.gz")
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if raw, err = gunzip(raw); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	lines := bytes.Split(raw, []byte{'\n'})
	for _, u := range updates {
		if u.Step >= len(lines) {
			return fmt.Errorf("%s: no line for step %d", path, u.Step)
		}
		if lines[u.Step], err = u.apply(lines[u.Step]); err != nil {
			return fmt.Errorf("%s: step %d: %w", path, u.Step, err)
		}
	}
	var zipped bytes.Buffer
	zw, err := gzip.NewWriterLevel(&zipped, gzip.BestCompression)
	if err != nil {
		return err
	}
	if _, err := zw.Write(bytes.Join(lines, []byte{'\n'})); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return os.WriteFile(path, zipped.Bytes(), 0o644)
}

// updateSummary says how many steps of a script were updated, by tool.
func updateSummary(name string, updates []Update) string {
	byTool := map[string]int{}
	for _, u := range updates {
		byTool[u.Tool]++
	}
	names := make([]string, 0, len(byTool))
	for tool := range byTool {
		names = append(names, tool)
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d expected answer(s) updated", name, len(updates))
	for _, tool := range names {
		fmt.Fprintf(&b, "\n  %-30s %6d", tool, byTool[tool])
	}
	return b.String()
}
