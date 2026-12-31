package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tsisar/alert-agent/internal/llm"
)

const groupNote = `{"summary":"Both servers are running low on storage.","assessment":"There is little headroom for new writes. This snapshot cannot show how fast storage is filling up.","next_check":"Which directories have grown the most recently?","support":[1,2]}`
const groupDraft = `{"findings":[{"id":"a","value_ref":"s1#/data/0/value/1","subject_ref":"s1#/data/0/metric/instance"},{"id":"b","value_ref":"s1#/data/1/value/1","subject_ref":"s1#/data/1/metric/instance"}],"summary_ids":["a","b"]}`

func TestBriefingGroup(t *testing.T) {
	call := requestTool()
	call.ToolCalls[0].Arguments = `{"expr":"100 * storage_bytes{kind=\"used\"} / ignoring(kind) (storage_bytes{kind=\"total\"} > 0)"}`
	const data = `{"data":[{"metric":{"instance":"node-a","extra":"unselected"},"value":[1700000000.456,"88.95555796380981"]},{"metric":{"instance":"node-b"},"value":[1700000000.957,"87.38936294434993"]}]}`
	payload := testPayload()
	payload.CommonLabels["severity"] = "warning"
	payload.CommonLabels["alertname"] = "Storage usage high"
	payload.Alerts[0].Labels["alertname"] = "Storage usage high"
	for _, tc := range []struct {
		name, note         string
		wantNote, wantCall bool
		age                time.Duration
	}{
		{"accepted", groupNote, true, true, 0},
		{"bad prose", strings.Replace(groupNote, "low", "99%", 1), false, true, 0},
		{"unavailable", "", false, true, 0},
		{"stale", groupNote, false, false, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &mockProvider{responses: []*llm.ChatResponse{call, answer(groupDraft)}}
			if tc.note != "" {
				p.responses = append(p.responses, answer(tc.note))
			}
			ex := fixedResult(data)
			ag := New(p, ex, testLLMConfig(), testPrompts()).WithBriefing().WithReferenceTime(time.Unix(1700000030, 0).Add(tc.age))
			got, err := ag.Run(t.Context(), payload, testScenario())
			if err != nil {
				t.Fatal(err)
			}
			if ex.calls != 1 || (len(p.requests) == 3) != tc.wantCall {
				t.Fatalf("tool calls %d, model calls %d", ex.calls, len(p.requests))
			}
			if tc.wantCall {
				req := p.requests[2]
				if len(req.Tools) != 0 || len(req.Messages) != 1 || strings.Contains(req.Messages[0].Content, "unselected") || !strings.Contains(req.Messages[0].Content, "88.96%") {
					t.Fatalf("unexpected briefing context %+v", req)
				}
			}
			for _, out := range []string{got.Summary, got.Report} {
				for _, forbidden := range []string{"s1#", "query_prometheus", "1700000", "88.955", "value=", "99%", "unselected"} {
					if strings.Contains(out, forbidden) {
						t.Errorf("found %q in %q", forbidden, out)
					}
				}
				for _, prose := range []string{"Both servers", "little headroom", "Which directories"} {
					if strings.Contains(out, prose) != tc.wantNote {
						t.Errorf("unexpected prose in %q", out)
					}
				}
			}
			if !strings.Contains(got.Report, "22:13:20 UTC") || !strings.Contains(got.Findings[0], "88.95555796380981") {
				t.Fatalf("%+v", got)
			}
			if tc.age > 0 {
				if strings.Contains(got.Summary, "88.96") || !strings.Contains(got.Summary, "No recent") {
					t.Error(got.Summary)
				}
			} else {
				for _, term := range []string{"Warning", "node-a", "88.96%", "node-b", "87.39%"} {
					if !strings.Contains(got.Summary, term) {
						t.Error(got.Summary)
					}
				}
			}
		})
	}
}

func TestBriefingContract(t *testing.T) {
	for _, invalid := range []string{"99 percent", "９ percent", "*urgent*", "<@channel>", "visit https://example.com", "run kubectl", "s1#/data", "restart the cluster"} {
		if _, ok := parseBriefing(strings.Replace(groupNote, "low", invalid, 1), map[int]bool{1: true, 2: true}); ok {
			t.Errorf("accepted %q", invalid)
		}
	}
	for _, invalid := range []string{"[]", "[1,1]", "[1,3]", "[0]", "[1],\"other\":true", "[1],\"support\":[2]"} {
		if _, ok := parseBriefing(strings.Replace(groupNote, "[1,2]", invalid, 1), map[int]bool{1: true, 2: true}); ok {
			t.Errorf("accepted %q", invalid)
		}
	}
	if _, ok := parseBriefing("```json\n"+groupNote+"\n```", map[int]bool{1: true, 2: true}); !ok {
		t.Fatal("valid JSON fence rejected")
	}
}

func TestPercentPresentation(t *testing.T) {
	for expr, want := range map[string]bool{"100 * size / size": true, "100 * size / seconds": false, "100 * size / (size > bool 0)": false, "size / size": false, "100 * size": false} {
		args, _ := json.Marshal(map[string]string{"expr": expr})
		obs := observation{call: llm.ToolCall{Arguments: string(args)}}
		if obs.percentQuery() != want {
			t.Error(expr)
		}
	}
	for r, want := range map[reading]string{
		{field: "used_percent", value: "81.25000"}:          "81.25%",
		{field: "value", value: "0.0001", unit: "%"}:        "0.0001%",
		{field: "value", value: "81.25"}:                    "81.25",
		{field: "used_percent", value: "81.25", unit: "ms"}: "81.25 ms",
	} {
		if r.valueText() != want {
			t.Errorf("%+v produced %q", r, r.valueText())
		}
	}
}

func TestBriefingWithheld(t *testing.T) {
	p := &mockProvider{}
	ag := New(p, fixedResult(""), testLLMConfig(), testPrompts()).WithBriefing()
	for _, tc := range []struct {
		name   string
		result Result
		want   string
	}{
		{"conflicting", Result{Diagnosis: Diagnosis{Status: conflicting}}, "withheld"},
		{"measurements with raw alert", Result{MeasurementFallback: true}, "withheld"},
		{"no budget", Result{}, "budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := tc.result
			res.display = &presentation{title: "Service health", rows: []reading{{field: "health", value: "down", selected: true}}}
			budget := newBudget(t.Context(), ag.limits)
			if tc.want == "budget" {
				budget.tokens = ag.limits.MaxTokens
			}
			if got := ag.present(t.Context(), budget, testPayload(), &res); got != tc.want || len(p.requests) > 0 || strings.Contains(res.Report, "s2#") {
				t.Fatalf("%s %+v", got, res)
			}
			if tc.name == "conflicting" && (!strings.Contains(res.Summary, "conflict") || strings.Contains(res.Summary, "down")) {
				t.Error(res.Summary)
			}
		})
	}
}

func TestBriefingExcludesLogExcerpts(t *testing.T) {
	p := &presentation{title: "Job failures", rows: []reading{
		{field: "log", value: "sensitive log line", logLine: true, selected: true},
		{field: "message", value: `{"reason":"sensitive"}`, selected: true},
	}}
	got := &Result{Diagnosis: Diagnosis{Status: "observations_only"}}
	p.render(testPayload(), got, analystNote{Summary: "The job failed to finish."})
	for _, text := range []string{got.Summary, got.Report} {
		if strings.Contains(text, "sensitive") || !strings.Contains(text, "The job failed") {
			t.Error(text)
		}
	}
}
