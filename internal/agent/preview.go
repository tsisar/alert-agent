package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/tsisar/alert-agent/internal/jsoncheck"
	"github.com/tsisar/alert-agent/internal/llm"
)

const readEvidence = "read_evidence"

func readTool() llm.Tool {
	return llm.Tool{
		Name:        readEvidence,
		Description: "Search an earlier Evidence source locally. Use source sN, optional case-sensitive substring contains (pointer or value) and offset (matching entries to skip). Cite the original references and line numbers. A page is partial. Never infer absence or totals from a page.",
		Parameters: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"source"},
			"properties": map[string]any{
				"source":   map[string]any{"type": "string", "pattern": "^s[1-9][0-9]*$"},
				"contains": map[string]any{"type": "string", "maxLength": 512},
				"offset":   map[string]any{"type": "integer", "minimum": 0},
			},
		},
	}
}

type evidenceQuery struct {
	Source   string `json:"source"`
	Contains string `json:"contains"`
	Offset   int    `json:"offset"`
}

func (e *evidence) parseQuery(args string) (evidenceQuery, bool) {
	var q evidenceQuery
	dec := json.NewDecoder(strings.NewReader(args))
	dec.DisallowUnknownFields()
	ok := jsoncheck.Unique([]byte(args), true) && dec.Decode(&q) == nil && q.Offset >= 0 && utf8.RuneCountInString(q.Contains) <= 512 && e.source(q.Source) != nil
	return q, ok
}

func (w *contextWindow) read(facts *evidence, index int, args string, limit int) string {
	w.reads++
	q, ok := facts.parseQuery(args)
	if !ok {
		return "Invalid read_evidence request. Use an existing source sN, optional contains and nonnegative offset."
	}
	view := &evidenceView{query: q, src: facts.source(q.Source)}
	w.views[index] = view
	return view.page(limit)
}

func (w *contextWindow) recorded(facts *evidence, index, limit int) string {
	n := len(facts.sources)
	q := evidenceQuery{Source: fmt.Sprintf("s%d", n)}
	view := &evidenceView{query: q, src: facts.sources[n-1], original: true}
	w.views[index] = view
	header := "Evidence " + q.Source + "\n"
	size := len(header) + len(view.src.content)
	// Structured results use the same exact references as read_evidence.
	if size <= limit && len(view.src.paths) == 1 && view.src.paths[0] == "" {
		return header + view.src.content
	}
	page := view.page(limit)
	if view.shown != nil {
		w.previews++
		w.removed += max(0, size-len(page))
	}
	return page
}

type selection struct {
	path string
	line int // zero selects the full scalar
}

type evidenceView struct {
	query    evidenceQuery
	src      *observation
	original bool
	shown    []selection // nil for an unabridged observation
}

// Commit visibility only after the request fits. Later history compaction
// must not revoke a reference the model has already read.
func (v *evidenceView) expose() {
	if v.original && v.shown != nil {
		v.src.visible = make(map[selection]bool)
	}
	if v.src.visible != nil {
		for _, ref := range v.shown {
			v.src.visible[ref] = true
		}
	}
	v.shown = nil
	v.original = false
}

// Render only admitted leaves. Never cut a value or reconstruct an array
// whose new indices would point to different measurements in the original.
func (v *evidenceView) page(limit int) string {
	q, src := v.query, v.src
	v.shown = []selection{}
	var b strings.Builder
	b.WriteString("Evidence " + q.Source + "\n")
	if src.truncated {
		b.WriteString("Source truncated. Narrow the query before drawing conclusions about totals or absence.\n")
	}
	const partial = "Partial view. Use read_evidence to search or page.\n"
	header := b.Len()
	const footer = 160
	matched, omitted := 0, false
	for _, path := range src.paths {
		if len(path) > 512 || !printable(path) {
			omitted = true
			continue
		}
		kind := ""
		if col := src.leaves[path].column; col != "" {
			kind = fmt.Sprintf(" (column %q)", col)
		} else if strings.HasSuffix(path, "/1") && src.leaves[path].arraySize == 2 {
			if _, field, ts, _ := src.sample(path); ts != "" && (field == "value" || field == "values") {
				kind = " (sample value)"
			}
		}
		value := src.leaves[path].value
		multiline := strings.Contains(value, "\n")
		pathMatch := strings.Contains(path, q.Contains) || strings.Contains(src.leaves[path].column, q.Contains)
		line := 0
		for raw := range strings.SplitSeq(value, "\n") {
			line++
			if multiline {
				raw = strings.TrimSuffix(raw, "\r")
			}
			if !pathMatch && !strings.Contains(raw, q.Contains) {
				continue
			}
			if len(raw) > 1024 || !printable(raw) || strings.TrimSpace(raw) == "" {
				omitted = true
				continue
			}
			if matched < q.Offset {
				matched++
				continue
			}
			sel := selection{path: path}
			ref := q.Source + "#" + path
			if multiline {
				ref += fmt.Sprintf(" line %d", line)
				sel.line = line
			}
			entry := fmt.Sprintf("%q = %q%s\n", ref, raw, kind)
			if len(entry)+footer+header > limit {
				matched++
				omitted = true
				continue
			}
			if b.Len()+len(entry)+footer > limit {
				b.WriteString(partial)
				fmt.Fprintf(&b, "Next offset=%d.\n", matched)
				if omitted {
					b.WriteString("Some entries omitted. Narrow the query.\n")
				}
				return b.String()
			}
			v.shown = append(v.shown, sel)
			b.WriteString(entry)
			matched++
		}
	}
	if omitted || q.Offset != 0 || q.Contains != "" {
		b.WriteString(partial)
	} else if v.original {
		// All admitted leaves were shown.
		v.shown = nil
	}
	if len(v.shown) == 0 && v.shown != nil {
		b.WriteString("No displayable matches at this offset.\n")
	}
	if omitted {
		b.WriteString("Some entries omitted. Narrow the query.\n")
	}
	return b.String()
}
