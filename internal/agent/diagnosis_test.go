package agent

import (
	"errors"
	"strings"
	"testing"

	"github.com/tsisar/alert-agent/internal/llm"
)

func TestHypothesisEvidence(t *testing.T) {
	var e evidence
	for i, args := range []string{`{"a":1,"b":2}`, `{"b":2,"a":1}`, `{"a":2}`} {
		e.record(llm.ToolCall{Name: "read", Arguments: args}, &llm.ToolResult{Content: []string{
			`{"value":12,"other":23}`, `{"other":23,"value":"12.00"}`, `{"value":19}`,
		}[i]})
	}
	const base = `{"findings":[
 {"id":"a","value_ref":"s1#/value"},
 {"id":"alias","value_ref":"s1#/value","line":1},
 {"id":"again","value_ref":"s2#/value"},
 {"id":"other","value_ref":"s1#/other"},
 {"id":"b","value_ref":"s3#/value"},
 {"id":"calc","op":"sub","left_id":"b","right_id":"a"}],`
	for _, tc := range []struct{ fields, status, quote string }{
		{`"finding_ids":["a","other"]`, "insufficient", "support from one query"},
		{`"finding_ids":["a","b"]`, "hypothesis", "multiple queries"},
		{`"finding_ids":["a"],"counter_ids":["b"]`, "conflicting", "supported by [1] — challenged by [5]"},
		{`"finding_ids":["a","a"]`, "", ""},
		{`"finding_ids":["a","again"]`, "", ""},
		{`"finding_ids":["alias"],"counter_ids":["a"]`, "", ""},
		{`"finding_ids":["a"],"counter_ids":["unknown"]`, "", ""},
		{`"finding_ids":["a"],"counter_ids":["b","b"]`, "", ""},
		{`"finding_ids":["calc"]`, "", ""},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			draft := base + `"hypotheses":[{"text":"Saturation",` + tc.fields + `}]}`
			got, err := e.validateReport(draft, 3, "Alert")
			if tc.status == "" {
				if got != nil || !errors.Is(err, ErrEvidenceMismatch) {
					t.Fatalf("%+v err=%v", got, err)
				}
				return
			}
			if err != nil || got.Diagnosis.Status != tc.status || !strings.Contains(got.Report, tc.quote) || strings.Contains(got.Summary, "Saturation") {
				t.Fatalf("%+v err=%v", got, err)
			}
			if tc.status == "conflicting" && got.Summary != "Alert — conflicting evidence." {
				t.Fatal(got.Summary)
			}
		})
	}
}

func TestRepeatedSamples(t *testing.T) {
	const original = `{"service":"api","timestamp":42,"value":12,"unit":"s"}`
	const draft = `{"findings":[{"id":"a","value_ref":"s1#/value"}]}`
	const series = `{"metric":{"service":"api","zone":"a"},"values":[[42,"12"]]}`
	const seriesDraft = `{"findings":[{"id":"a","value_ref":"s1#/values/0/1"}]}`
	for _, tc := range []struct {
		name, first, second, draft string
		conflict                   bool
	}{
		{"same sample", original, strings.Replace(original, "12", "95", 1), draft, true},
		{"single line alias", original, strings.Replace(original, "12", "95", 1), strings.Replace(draft, `"id":"a"`, `"id":"a","line":1`, 1), true},
		{"equal decimal", original, strings.Replace(original, "12", "1.20e1", 1), draft, false},
		{"later", original, `{"service":"api","timestamp":43,"value":95,"unit":"s"}`, draft, false},
		{"different unit", original, `{"service":"api","timestamp":42,"value":95,"unit":"ms"}`, draft, false},
		{"different subject", original, `{"service":"worker","timestamp":42,"value":95,"unit":"s"}`, draft, false},
		{"another query", original, strings.Replace(original, "12", "95", 1), draft, false},
		{"no time", `{"value":12}`, `{"value":95}`, draft, false},
		{"series", series, strings.Replace(series, "12", "95", 1), seriesDraft, true},
		{"different labels", series, `{"metric":{"service":"api","zone":"b"},"values":[[42,"95"]]}`, seriesDraft, false},
		{"changed label set", series, `{"metric":{"service":"api"},"values":[[42,"95"]]}`, seriesDraft, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e evidence
			call := llm.ToolCall{Name: "lookup", Arguments: `{"key":"a","mode":"all"}`}
			e.record(call, &llm.ToolResult{Content: tc.first})
			call.Arguments = `{"mode":"all","key":"a"}`
			if tc.name == "another query" {
				call.Arguments = `{"key":"b"}`
			}
			e.record(call, &llm.ToolResult{Content: tc.second})
			got, err := e.validateReport(tc.draft, 2, "Alert")
			if err != nil || (got.Diagnosis.Status == "conflicting") != tc.conflict || strings.Contains(got.Summary, "12") == tc.conflict {
				t.Fatalf("%+v err=%v", got, err)
			}
			if tc.conflict && (!strings.Contains(got.Report, "s2#/") || strings.Contains(got.Report, "95")) {
				t.Fatal(got.Report)
			}
		})
	}
}

func TestSourceAttribution(t *testing.T) {
	var e evidence
	e.record(llm.ToolCall{Name: "read"}, &llm.ToolResult{Content: `{"rootCause":"Lease expired","message":"Guess","root_cause":true,"value":123}`})
	for _, id := range []string{"plain", "boolean", "derived", "number", "absent"} {
		draft := `{"findings":[{"id":"plain","value_ref":"s1#/message"},{"id":"number","value_ref":"s1#/value"},{"id":"boolean","value_ref":"s1#/root_cause"},{"id":"derived","op":"round","left_id":"number"}],"root_cause_id":"` + id + `"}`
		if got, err := e.validateReport(draft, 1, "alert"); got != nil || !errors.Is(err, ErrEvidenceMismatch) {
			t.Fatalf("%s %+v %v", id, got, err)
		}
	}
	const base = `{"findings":[{"id":"cause","value_ref":"s1#/rootCause"},{"id":"val","value_ref":"s1#/value"}],"root_cause_id":"cause"`
	for _, tc := range []struct{ suffix, want string }{
		{"}", "source_reported"},
		{`,"missing":["Trace unavailable"]}`, "insufficient"},
		{`,"hypotheses":[{"text":"Lease expired","finding_ids":["cause"],"counter_ids":["val"]}]}`, "conflicting"},
	} {
		got, err := e.validateReport(base+tc.suffix, 1, "alert")
		if err != nil || got.Diagnosis.Status != tc.want || strings.Contains(got.Summary, "Lease expired") || strings.Contains(got.Report, "Reported by the source in [1]") != (tc.want == "source_reported") {
			t.Fatalf("%+v %v", got, err)
		}
	}
}
