package stations

import (
	"strings"

	"whereismytrain/internal/jsx"
)

// ParseCSV parses a CSV string into one map per row, keyed by the header
// (port of src/utils/csvParser.ts, a line-based parser, kept as it is):
//
//   - the content is trimmed (which also drops a byte order mark) and split
//     at "\n"; fewer than two lines give no rows;
//   - every line after the header is a row, blank lines included (all values "");
//   - values are trimmed, so the "\r" of a CRLF file disappears;
//   - a missing value (short row) is "";
//   - a quoted field may contain commas and doubled quotes, but not a line break.
//
// When a header name is repeated the last column wins, and a column named
// "__proto__" is dropped, as with the JavaScript object the TypeScript builds.
func ParseCSV(content string) []map[string]string {
	table := parseCSVTable(content)
	rows := make([]map[string]string, len(table.rows))
	for i, values := range table.rows {
		row := make(map[string]string, len(table.headers))
		for index, header := range table.headers {
			if header == "__proto__" {
				continue // obj['__proto__'] = 'text' sets nothing
			}
			row[header] = valueAt(values, index)
		}
		rows[i] = row
	}
	return rows
}

// csvTable is a parsed CSV file before the rows are given their keys.
type csvTable struct {
	headers []string
	rows    [][]string
}

func parseCSVTable(content string) csvTable {
	lines := strings.Split(jsx.Trim(content), "\n")
	if len(lines) < 2 {
		return csvTable{}
	}
	table := csvTable{headers: parseCSVLine(lines[0]), rows: make([][]string, len(lines)-1)}
	for i, line := range lines[1:] {
		table.rows[i] = parseCSVLine(line)
	}
	return table
}

// column returns the index of the column that row[name] reads: the last one
// with that header, or -1 when there is none (the TypeScript sees undefined).
func (t csvTable) column(name string) int {
	if name == "__proto__" {
		return -1
	}
	for i := len(t.headers) - 1; i >= 0; i-- {
		if t.headers[i] == name {
			return i
		}
	}
	return -1
}

// valueAt is the TypeScript's values[index] || "": a missing value is empty.
func valueAt(values []string, index int) string {
	if index < 0 || index >= len(values) {
		return ""
	}
	return values[index]
}

// parseCSVLine parses a single line of a CSV file, handling quoted fields.
func parseCSVLine(line string) []string {
	result := []string{}
	var current strings.Builder
	inQuotes := false
	i := 0

	for i < len(line) {
		char := line[i]

		if char == '"' {
			if inQuotes && i+1 < len(line) && line[i+1] == '"' {
				current.WriteByte('"')
				i += 2
			} else {
				inQuotes = !inQuotes
				i++
			}
		} else if char == ',' && !inQuotes {
			result = append(result, jsx.Trim(current.String()))
			current.Reset()
			i++
		} else {
			current.WriteByte(char)
			i++
		}
	}

	result = append(result, jsx.Trim(current.String()))
	return result
}
