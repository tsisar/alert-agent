package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/prometheus/prometheus/promql/parser"
	"github.com/tsisar/alert-agent/internal/model"
)

// Keep display fields separate from the exact replay findings. Never recover
// a subject, unit or number by parsing a model-written sentence.
type reading struct {
	logLine                                    bool
	subject, detail, field, value, unit, stamp string
	age                                        sampleAge
	selected                                   bool
}

type presentation struct {
	title, conclusions string
	rows               []reading
}

func (d reportDraft) presentation(name string, facts map[string]fact, conclusions string) *presentation {
	p := &presentation{title: summaryName(name), conclusions: conclusions}
	selected := make(map[string]bool, len(d.SummaryIDs))
	for _, id := range d.SummaryIDs {
		selected[id] = true
	}
	for _, f := range d.Findings {
		item := facts[f.ID]
		if item.conflict != "" {
			p.conclusions = strings.ReplaceAll(p.conclusions, inline(item.conflict), "another reading")
		}
		r := item.display
		r.age = item.age
		r.selected = selected[f.ID] && !item.causeField && item.age <= undated && !strings.ContainsAny(item.text, "<>\x60\\") && !strings.Contains(item.text, "](")
		p.rows = append(p.rows, r)
	}
	return p
}

func operationName(op string) string {
	switch op {
	case "percent":
		return "Percentage"
	case "round":
		return "Rounded value"
	case "div":
		return "Ratio"
	case "mul":
		return "Product"
	case "sub":
		return "Difference"
	case "add":
		return "Total"
	}
	return op
}

// Recognize a narrowly defined percentage query, independent of the alert
// name. A threshold in a title does not determine a measurement's unit.
func (s *observation) percentQuery() bool {
	if s.percentage != nil {
		return *s.percentage
	}
	s.percentage = new(bool)
	var q struct{ Expr string }
	if json.Unmarshal([]byte(s.call.Arguments), &q) != nil {
		return false
	}
	expr, err := parser.NewParser(parser.Options{}).ParseExpr(q.Expr)
	if err != nil {
		return false
	}
	div, ok := expr.(*parser.BinaryExpr)
	if !ok || div.Op != parser.DIV {
		return false
	}
	mul, ok := div.LHS.(*parser.BinaryExpr)
	if !ok || mul.Op != parser.MUL {
		return false
	}
	n, ok := mul.LHS.(*parser.NumberLiteral)
	if !ok || n.Val != 100 {
		return false
	}
	a, ok := mul.RHS.(*parser.VectorSelector)
	if !ok || a.Name == "" {
		return false
	}
	denom := div.RHS
	if paren, ok := denom.(*parser.ParenExpr); ok {
		denom = paren.Expr
	}
	if guard, ok := denom.(*parser.BinaryExpr); ok {
		zero, ok := guard.RHS.(*parser.NumberLiteral)
		if !ok || guard.Op != parser.GTR || guard.ReturnBool || zero.Val != 0 {
			return false
		}
		denom = guard.LHS
	}
	b, ok := denom.(*parser.VectorSelector)
	*s.percentage = ok && a.Name == b.Name
	return *s.percentage
}

func (r reading) valueText() string {
	unit := r.unit
	if unit == "" && (r.field == "percent" || strings.HasSuffix(r.field, "_percent")) {
		unit = "%"
	}
	if unit == "percent" {
		unit = "%"
	}
	if unit == "%" {
		if n, err := operand(r.value); err == nil {
			rounded := n.FloatString(2)
			if n.Sign() != 0 && (rounded == "0.00" || rounded == "-0.00") {
				return r.value + "%"
			}
			return strings.TrimRight(strings.TrimRight(rounded, "0"), ".") + "%"
		}
	}
	if unit != "" && decimalValue.MatchString(r.value) {
		return r.value + " " + unit
	}
	return r.value
}

// Logs and serialized records are input for the explanation, not excerpts
// to paste into a message. Keep raw text available to offline scoring.
func (r reading) excerpt() bool {
	val := strings.TrimSpace(r.value)
	return r.logLine || len(val) > 160 || strings.ContainsAny(val, "{}") || strings.HasPrefix(val, "[") ||
		strings.Contains(val, "#/") || strings.Contains(val, "://") || strings.ContainsAny(r.field+r.subject+r.unit, "{}")
}

func (r reading) line() string {
	if r.excerpt() {
		return "Text observation"
	}
	var parts []string
	if r.subject != "" {
		parts = append(parts, inline(r.subject))
	}
	if r.field != "" && r.field != "value" && r.field != "values" && !strings.Contains(r.field, "__") {
		label := strings.ReplaceAll(strings.TrimSuffix(r.field, "_percent"), "_", " ")
		if strings.ContainsAny(label, "*[]<>\x60@\\") {
			label = inline(label)
		}
		parts = append(parts, label)
	}
	val := r.valueText()
	if decimalValue.MatchString(strings.TrimSuffix(val, "%")) {
		val = "**" + val + "**"
	} else {
		val = inline(val)
	}
	parts = append(parts, val)
	return strings.Join(parts, " · ")
}

func (p *presentation) render(payload *model.WebhookPayload, res *Result, note analystNote) {
	name := p.title
	if strings.ContainsAny(name, "*[]<>\x60@\\") {
		name = inline(name)
	}
	header := name
	if sev, ok := sharedValue(payload, "severity"); ok {
		switch strings.ToLower(sev) {
		case "warning":
			header = "⚠️ **Warning** · " + name
		case "critical":
			header = "🔴 **Critical** · " + name
		case "info":
			header = "**Info** · " + name
		}
	}
	var chat, doc strings.Builder
	chat.WriteString(header)
	doc.WriteString("# " + name)
	if res.Diagnosis.Status == conflicting {
		const warning = "\n\nThe evidence conflicts. Check the sources before acting."
		chat.WriteString(warning)
		doc.WriteString(warning)
	} else {
		if note.Summary != "" {
			chat.WriteString("\n\n" + note.Summary + " " + note.Assessment)
			doc.WriteString("\n\n" + note.Summary + "\n\n## What this means\n\n" + note.Assessment)
		}
		count := 0
		more := false
		for _, r := range p.rows {
			if !r.selected || r.excerpt() {
				continue
			}
			line := r.line()
			if r.age == undated {
				line += " (time unknown)"
			}
			if count >= 6 || utf8.RuneCountInString(line) > 200 || chat.Len()+len(line) > 1600 {
				more = true
				break
			}
			if count == 0 {
				chat.WriteString("\n")
			}
			chat.WriteString("\n• " + line)
			count++
		}
		if more {
			chat.WriteString("\n\nSee the report for details.")
		} else if count == 0 && note.Summary == "" {
			if res.Freshness.needsUpdate() {
				chat.WriteString("\n\nNo recent measurement was available.")
			} else {
				chat.WriteString("\n\nSee the report for details.")
			}
		}
		if note.NextCheck != "" {
			chat.WriteString("\n\n**Next check** · " + note.NextCheck)
			doc.WriteString("\n\n## What to check next\n\n" + note.NextCheck)
		}
	}
	shown := false
	details := res.Diagnosis.Status != "observations_only" && p.conclusions != ""
	for i, r := range p.rows {
		if !details && r.excerpt() {
			continue
		}
		if !shown {
			doc.WriteString("\n\n## What we found\n")
			shown = true
		}
		doc.WriteString("\n- ")
		if details {
			fmt.Fprintf(&doc, "[%d] ", i+1)
		}
		doc.WriteString(r.line())
		if r.detail != "" && !r.excerpt() && !strings.ContainsAny(r.detail, "{}<>\x60\\") && !strings.Contains(r.detail, "://") {
			doc.WriteString(" · " + inline(r.detail))
		}
		if at, ok := sampleTime(r.stamp); ok {
			doc.WriteString(" · " + at.Format("02 Jan 2006, 15:04:05 UTC"))
		}
		if r.age != recent {
			doc.WriteString(" (" + r.age.label() + ")")
		}
	}
	if !shown && note.Summary == "" {
		doc.WriteString("\n\nThe investigation returned text only. Check the original source for details.")
	}
	if details {
		doc.WriteString(p.conclusions)
	}
	res.Summary = chat.String()
	res.Report = doc.String()
}
