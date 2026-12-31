package agent

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
)

func (e *evidence) source(id string) *observation {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "s"))
	if err != nil || n < 1 || n > len(e.sources) || id != "s"+strconv.Itoa(n) {
		return nil
	}
	return e.sources[n-1]
}

// References address only the filtered leaf index, never the raw payload.
// The run-local ordinal is independent of model-supplied tool call IDs.
func (e *evidence) directFact(f finding) (fact, error) {
	id, path, ok := strings.Cut(f.Value, "#")
	src := e.source(id)
	if !ok || src == nil || f.Left != "" || f.Right != "" || f.Places != 0 {
		return fact{}, fmt.Errorf("%w: expected value_ref sN#/path from an available result", ErrEvidenceMismatch)
	}
	value, ok := src.leaves[path]
	raw := value.value
	if !ok || len(path) > 512 || !printable(path) {
		return fact{}, fmt.Errorf("%w: value_ref must select an admitted scalar", ErrEvidenceMismatch)
	}
	if src.visible != nil {
		sel := selection{path: path}
		if f.Line != nil && strings.Contains(raw, "\n") {
			sel.line = *f.Line
		}
		if !src.visible[sel] {
			return fact{}, fmt.Errorf("%w: read the exact value or line with read_evidence before citing", ErrEvidenceMismatch)
		}
	}
	citation := src.call.Name + " " + f.Value
	if f.Line != nil {
		if *f.Line < 1 {
			return fact{}, ErrInvalidReport
		}
		line := 0
		for s := range strings.SplitSeq(raw, "\n") {
			line++
			if line == *f.Line {
				raw = strings.TrimSuffix(s, "\r")
				break
			}
		}
		if line != *f.Line || strings.TrimSpace(raw) == "" {
			return fact{}, fmt.Errorf("%w: missing line", ErrEvidenceMismatch)
		}
		citation += fmt.Sprintf(" line %d", line)
	}
	if len(raw) > 1024 || !printable(raw) {
		return fact{}, fmt.Errorf("%w: select one short printable line or narrow the query", ErrEvidenceMismatch)
	}
	row, field, timestamp, unit := src.sample(path)
	if len(unit) > 64 || len(timestamp) > 128 || !printable(unit+timestamp) {
		return fact{}, ErrEvidenceMismatch
	}
	var prefix, subject, subjectField string
	if f.Subject != "" {
		sid, sp, ok := strings.Cut(f.Subject, "#")
		subjectLeaf, found := src.leaves[sp]
		if src.visible != nil && !src.visible[selection{path: sp}] {
			return fact{}, fmt.Errorf("%w: read the subject with read_evidence before citing", ErrEvidenceMismatch)
		}
		subject = subjectLeaf.value
		owner, label := splitPath(sp)
		if subjectLeaf.column != "" {
			label = subjectLeaf.column
		}
		if !ok || sid != id || !found || isCauseField(label) || (subjectLeaf.arraySize != 0 && subjectLeaf.column == "") || sp == path || len(sp) > 512 || len(subject) > 256 || !printable(sp+subject) ||
			(owner != row && owner != row+"/metric" && owner != row+"/labels") {
			return fact{}, fmt.Errorf("%w: subject_ref and value_ref must belong to the same record", ErrEvidenceMismatch)
		}
		subjectField = label
		prefix = label + "=" + subject + " · "
		citation += " + " + f.Subject
	} else if row != "" {
		prefix = row + " · "
	}
	causeField := isCauseField(field)
	displayField := field
	if field == "" {
		field = src.call.Name
	}
	text := prefix + field + "=" + raw
	if unit != "" && field != "unit" && field != "timestamp" && decimalValue.MatchString(raw) {
		text += " " + unit
	}
	if timestamp != "" && field != "timestamp" {
		text += " @ " + timestamp
	}
	ref := &observationRef{request: src.request, path: path, timestamp: timestamp, value: comparableValue(raw)}
	if f.Line != nil && strings.Contains(value.value, "\n") {
		ref.line = *f.Line
	}
	item := fact{
		display: reading{subject: subject, field: displayField, value: raw, unit: unit, stamp: timestamp, logLine: f.Line != nil},
		age:     e.window.classify(timestamp), text: text, scalar: raw, unit: unit, citation: citation, origin: ref,
	}
	item.causeField = causeField
	// Keep explicit service or workload identities even when a metric
	// also carries labels for the exporter that collected it.
	if subject == "" || subjectField == "device" || subjectField == "path" || subjectField == "mountpoint" {
		if identity := src.resource(row, path); identity != "" && identity != subject {
			item.display.subject = identity
			item.display.detail = subject
		}
	}
	if item.unit == "" && (field == "value" || field == "values") && strings.HasSuffix(path, "/1") && timestamp != "" && isPrometheus(src.call.Name) && src.percentQuery() {
		item.display.unit = "%"
	}
	item.sourceClaim = causeField && value.isString && f.Line == nil && !decimalValue.MatchString(strings.TrimSpace(raw))
	if timestamp != "" && ref.line == 0 && field != "timestamp" && field != "unit" {
		e.compareSamples(&item, src, row)
	}
	// Keep the quoted time in text and use a common instant for identity.
	if at, ok := sampleTime(timestamp); ok {
		ref.timestamp = at.Format(time.RFC3339Nano)
	}
	return item, nil
}

func splitPath(path string) (string, string) {
	i := strings.LastIndexByte(path, '/')
	if i < 0 {
		return "", ""
	}
	return path[:i], strings.ReplaceAll(strings.ReplaceAll(path[i+1:], "~1", "/"), "~0", "~")
}

func printable(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

func (src *observation) sample(path string) (row, field, timestamp, unit string) {
	row, field = splitPath(path)
	if cell := src.leaves[path]; cell.column != "" {
		return row, cell.column, cell.timestamp, ""
	}
	// A time series point may be a [timestamp, value] tuple. Keep the
	// sample time with the value and match labels only within this series.

	if field == "1" && src.leaves[path].arraySize == 2 {
		parent, key := splitPath(row)
		if _, err := strconv.Atoi(key); err == nil {
			if series, group := splitPath(parent); group == "values" {
				parent, key = series, group
			}
		}
		if key == "value" || key == "values" {
			if t := src.leaves[row+"/0"].value; t != "" {
				timestamp = t
				row, field = parent, key
			}
		}
	}
	if timestamp == "" {
		timestamp = src.leaves[row+"/timestamp"].value
	}
	unit = src.leaves[row+"/unit"].value
	return row, field, timestamp, unit
}

var resourceLabels = [...]string{"host", "hostname", "instance", "node", "pod", "exported_service", "service"}

// Only use visible, same-record labels for display. Never borrow a host
// from the alert or from a sibling measurement in the query result.
func (src *observation) resource(row, path string) string {
	label := func(key string) string {
		v := src.leaves[key]
		if key == path || !v.isString || len(v.value) > 128 || !printable(v.value) ||
			strings.ContainsAny(v.value, "<>\x60\\[]{}@") || strings.Contains(v.value, "://") ||
			(src.visible != nil && !src.visible[selection{path: key}]) {
			return ""
		}
		return v.value
	}
	if cell := src.leaves[path]; cell.column != "" {
		if cell.resourcePath == "" {
			return ""
		}
		return label(cell.resourcePath)
	}
	for _, name := range resourceLabels {
		for _, base := range []string{row, row + "/metric", row + "/labels"} {
			if v := label(base + "/" + name); v != "" {
				return v
			}
		}
	}
	return ""
}
