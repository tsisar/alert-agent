package agent

import (
	"encoding/json"
	"strconv"
	"strings"
)

// Do not treat unrelated lists of database table names as query responses.
func isTableResult(v map[string]any, tables []any) bool {
	if _, ok := v["rowCount"]; ok {
		return true
	}
	for _, entry := range tables {
		if table, ok := entry.(map[string]any); ok && table["columns"] != nil && table["rows"] != nil {
			return true
		}
	}
	return false
}

// In a tabular response, result is the yield name. Bypass the ordinary
// result envelope and keep query text, counts and column headers out of facts.
func (e *evidence) collectTables(ref origin, tables []any) bool {
	found := false
	for i, raw := range tables {
		if e.overLimit() {
			return false
		}
		table, ok := raw.(map[string]any)
		if !ok || failedResult(table) {
			continue
		}
		columns, _ := table["columns"].([]any)
		rows, _ := table["rows"].([]any)
		tableRef := ref.child(strconv.Itoa(i))
		// Some tools return named records instead of positional cells.
		if len(rows) > 0 {
			if _, named := rows[0].(map[string]any); named {
				if e.collect(tableRef.child("rows"), rows, 0) {
					found = true
				}
				continue
			}
		}
		if e.collectTable(tableRef, columns, rows) {
			found = true
		}
	}
	return found
}

// Preserve the original indices even when some rows or cells are unusable.
// Flux uses _field to name the measurement in the _value column.
func (e *evidence) collectTable(ref origin, columns, rows []any) bool {
	if len(columns) == 0 || len(columns) > maxEvidenceFields {
		return false
	}
	index := make(map[string]int, len(columns))
	for i, raw := range columns {
		name, ok := raw.(string)
		if _, duplicate := index[name]; !ok || duplicate || !validColumn(name) {
			return false
		}
		index[name] = i
	}
	found := false
	for i, raw := range rows {
		row, ok := raw.([]any)
		if !ok || len(row) != len(columns) {
			continue
		}
		parent := ref.child("rows").child(strconv.Itoa(i))
		for j, value := range row {
			if e.overLimit() {
				return false
			}
			switch value.(type) {
			case string, json.Number, bool:
			default:
				continue
			}
			path := parent.child(strconv.Itoa(j))
			if e.collect(path, value, len(row)) {
				found = true
			}
		}
		// Resolve context only from admitted cells of the same row.
		cell := func(name string) leaf {
			if n, ok := index[name]; ok {
				return ref.source.leaves[parent.child(strconv.Itoa(n)).path]
			}
			return leaf{}
		}
		ts := cell("_time").value
		if ts == "" {
			ts = cell("timestamp").value
		}
		field := cell("_field")
		// Use a physical column, never a metric named "host" via _field.
		var resourcePath string
		for _, name := range resourceLabels {
			if cell(name).isString {
				resourcePath = parent.child(strconv.Itoa(index[name])).path
				break
			}
		}
		for j, raw := range columns {
			path := parent.child(strconv.Itoa(j)).path
			item, ok := ref.source.leaves[path]
			if !ok {
				continue
			}
			item.column = raw.(string)
			if item.column == "_value" && field.isString && validColumn(field.value) && !isCauseField(field.value) {
				item.column = field.value
			}
			item.timestamp = ts
			item.resourcePath = resourcePath
			ref.source.leaves[path] = item
		}
	}
	return found
}

func validColumn(name string) bool {
	return len(name) <= 128 && strings.TrimSpace(name) != "" && printable(name)
}
