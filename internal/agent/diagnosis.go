package agent

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// Diagnosis describes the evidence behind a report. No state asserts that a
// proposed cause has been independently verified.
type Diagnosis struct {
	Status                         string
	Hypotheses, Conflicts, Missing int
	NeedsRecent                    bool
}

const conflicting = "conflicting"

type queryID [sha256.Size]byte

// A call ID or finding ID can be changed without obtaining new evidence.
type observationRef struct {
	request                queryID
	path, timestamp, value string
	line                   int
}

func isCauseField(field string) bool {
	return strings.EqualFold(field, "root_cause") || strings.EqualFold(field, "rootCause")
}

func comparableValue(raw string) string {
	if n, err := operand(raw); err == nil {
		return "number:" + n.RatString()
	}
	return "text:" + raw
}

// Only compare repeat queries for the same field and record. The same
// instant can be encoded in different units or with different UTC offsets.
func (e *evidence) compareSamples(item *fact, src *observation, row string) {
	ref := item.origin
	at, valid := sampleTime(ref.timestamp)
	if valid && item.age == recent && src.hasLaterPoint(row, ref.path, at, e.window.asOf) {
		item.age = historical
	}
	for i, other := range e.sources {
		if other == src || other.request != src.request {
			continue
		}
		candidate, ok := other.leaves[ref.path]
		if !ok || candidate.column != src.leaves[ref.path].column {
			continue
		}
		r, _, raw, unit := other.sample(ref.path)
		if r != row || raw == "" || unit != item.unit {
			continue
		}
		t, parsed := sampleTime(raw)
		sameTime := raw == ref.timestamp || (valid && parsed && t.Equal(at))
		newer := item.age == recent && parsed && t.After(at) && !t.After(e.window.asOf)
		if !newer && (!sameTime || ref.value == comparableValue(candidate.value)) {
			continue
		}
		if !sameContext(src, other, row, ref.path) || !sameContext(other, src, row, ref.path) {
			continue
		}
		if newer {
			item.age = historical
		} else {
			item.conflict = fmt.Sprintf("s%d#%s", i+1, ref.path)
			return
		}
	}
}

// Check sibling fields and series labels in both directions. Never equate
// two resources just because they occupied the same array index.
func sameContext(a, b *observation, row, path string) bool {
	for key, value := range a.leaves {
		if key == path || key == row+"/timestamp" || value.column == "_time" || value.column == "timestamp" {
			continue
		}
		idx := strings.LastIndexByte(key, '/')
		if idx < 0 {
			continue
		}
		owner := key[:idx]
		if (owner == row || owner == row+"/metric" || owner == row+"/labels") && (b.leaves[key].value != value.value || b.leaves[key].column != value.column) {
			return false
		}
	}
	return true
}

func (d reportDraft) diagnose(report *strings.Builder, facts map[string]fact, freshness Freshness) (Diagnosis, error) {
	cause := facts[d.RootCauseID]
	out := Diagnosis{NeedsRecent: freshness.needsUpdate() || cause.age > undated, Hypotheses: len(d.Hypotheses), Missing: len(d.Missing)}
	if d.RootCauseID != "" && !cause.sourceClaim {
		return Diagnosis{}, fmt.Errorf("%w: root_cause_id requires a direct root_cause or rootCause text field. Otherwise omit it and use hypotheses", ErrEvidenceMismatch)
	}
	for _, f := range d.Findings {
		item := facts[f.ID]
		if item.conflict == "" {
			continue
		}
		if out.Conflicts == 0 {
			report.WriteString("\n\n## Conflicting measurements\n")
		}
		out.Conflicts++
		fmt.Fprintf(report, "\n- [%d] differs from %s at the same sample time. Check both responses.", item.number, inline(item.conflict))
	}
	crossChecked := false
	if len(d.Hypotheses) > 0 {
		report.WriteString("\n\n## Hypotheses (unverified)\n")
	}
	for i, h := range d.Hypotheses {
		if !validNote(h.Text) || len(h.FindingIDs) == 0 || len(h.FindingIDs)+len(h.CounterIDs) > maxFindings {
			return Diagnosis{}, fmt.Errorf("%w: hypotheses[%d] requires plain text without numbers and supporting finding_ids", ErrInvalidReport, i)
		}
		fmt.Fprintf(report, "\n- %s", inline(h.Text))
		seen := make(map[observationRef]bool)
		queries := make(map[queryID]bool)
		for side, ids := range [][]string{h.FindingIDs, h.CounterIDs} {
			if len(ids) == 0 {
				continue
			}
			if side == 0 {
				report.WriteString(" — supported by")
			} else {
				report.WriteString(" — challenged by")
				out.Conflicts++
			}
			for _, id := range ids {
				item := facts[id]
				if item.origin == nil || seen[*item.origin] {
					return Diagnosis{}, fmt.Errorf("%w: hypotheses[%d] requires distinct direct observations across finding_ids and counter_ids", ErrEvidenceMismatch, i)
				}
				seen[*item.origin] = true
				if side == 0 && item.age <= undated {
					queries[item.origin.request] = true
				}
				fmt.Fprintf(report, " [%d]", item.number)
			}
		}
		if len(queries) > 1 {
			crossChecked = true
		} else if len(queries) == 1 {
			report.WriteString(" (support from one query)")
		} else {
			report.WriteString(" (no timely support)")
		}
	}
	report.WriteString("\n\n## Root cause\n\n")
	switch {
	case out.Conflicts > 0:
		out.Status = conflicting
		report.WriteString("Unresolved. Evidence conflicts.")
	case out.NeedsRecent:
		out.Status = "insufficient"
		report.WriteString("Unresolved. The selected evidence does not establish the current state.")
	case out.Missing > 0:
		out.Status = "insufficient"
		report.WriteString("Unresolved. Evidence is missing.")
	case d.RootCauseID != "":
		out.Status = "source_reported"
		fmt.Fprintf(report, "Reported by the source in [%d]. Causality remains unverified.", cause.number)
	case crossChecked:
		out.Status = "hypothesis"
		report.WriteString("Unconfirmed. A hypothesis cites multiple queries.")
	case out.Hypotheses > 0:
		out.Status = "insufficient"
		report.WriteString("Unresolved. No hypothesis has support from multiple eligible queries.")
	default:
		out.Status = "observations_only"
		report.WriteString("No cause established.")
	}
	return out, nil
}
