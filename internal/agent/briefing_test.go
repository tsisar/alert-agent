package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tsisar/alert-agent/internal/llm"
)

const groupNote = `{"summary":"Grafana flagged low disk space on both servers.","assessment":"If this persists, new writes could fail.","next_check":"Which directories have grown the most recently?","support":[1,2]}`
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
		name, note string
		wantNote   bool
		calls      int
		age        time.Duration
	}{
		{"accepted", groupNote, true, 3, 0},
		{"bad prose", strings.Replace(groupNote, "low", "99%", 1), false, 4, 0},
		{"unavailable", "", false, 3, 0},
		{"stale", groupNote, false, 2, time.Hour},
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
			if ex.calls != 1 || len(p.requests) != tc.calls {
				t.Fatalf("tool calls %d, model calls %d", ex.calls, len(p.requests))
			}
			if tc.calls > 2 {
				req := p.requests[2]
				if len(req.Tools) != 0 || len(req.Messages) != 1 || strings.Contains(req.Messages[0].Content, "node-a") || strings.Contains(req.Messages[0].Content, "unselected") || !strings.Contains(req.Messages[0].Content, "88.96%") {
					t.Fatalf("unexpected briefing context %+v", req)
				}
			}
			for _, out := range []string{got.Summary, got.Report} {
				for _, forbidden := range []string{"s1#", "query_prometheus", "1700000", "88.955", "value=", "99%", "unselected"} {
					if strings.Contains(out, forbidden) {
						t.Errorf("found %q in %q", forbidden, out)
					}
				}
				for _, prose := range []string{"both servers", "new writes", "Which directories"} {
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

func TestBriefingRejectsUnsupportedClaims(t *testing.T) {
	for _, claim := range []string{
		"no data being reported", "missing timestamps", "a problem affecting service availability",
		"a failure due to network issues", "eighty five percent use", "zero readings", "rising usage", "high disk capacity", "space exhaustion",
	} {
		text := strings.Replace(groupNote, "low disk space", claim, 1)
		if _, ok := parseBriefing(text, map[int]bool{1: true, 2: true}); ok {
			t.Errorf("accepted %s", claim)
		}
	}
	if _, ok := parseBriefing(strings.Replace(groupNote, "If this persists, new writes could fail.", "Writes have already failed.", 1), map[int]bool{1: true, 2: true}); ok {
		t.Fatal("accepted unsupported impact")
	}
	content := strings.ReplaceAll(strings.ReplaceAll(groupNote, ".", " . "), "?", " ? ")
	if n, ok := parseBriefing(content, map[int]bool{1: true, 2: true}); !ok || strings.Contains(n.Summary, " .") || strings.Contains(n.NextCheck, " ?") {
		t.Fatalf("normalization failed: %+v", n)
	}
}

func TestBriefingRetriesWithinBudget(t *testing.T) {
	invalid := answer(strings.Replace(groupNote, "[1,2]", "[1,99]", 1))
	for _, tc := range []struct {
		name      string
		limit     int
		responses []*llm.ChatResponse
		want      string
		attempts  int
	}{
		{"unverified role", 5, []*llm.ChatResponse{answer(strings.Replace(groupNote, "both servers", "the primary server", 1)), answer(groupNote)}, "accepted", 2},
		{"correct invalid reference", 5, []*llm.ChatResponse{invalid, answer(groupNote)}, "accepted", 2},
		{"incomplete", 5, []*llm.ChatResponse{{FinishReason: llm.FinishReasonLength}, answer(groupNote)}, "accepted", 2},
		{"unexpected tool", 5, []*llm.ChatResponse{requestTool(), answer(groupNote)}, "accepted", 2},
		{"configured cap", 2, []*llm.ChatResponse{invalid, invalid, answer(groupNote)}, "invalid", 2},
		{"default cap", 5, []*llm.ChatResponse{invalid, invalid, invalid, invalid, invalid, answer(groupNote)}, "invalid", 5},
		{"token budget", 5, []*llm.ChatResponse{{Content: "bad", FinishReason: llm.FinishReasonStop, PromptTokens: 200000}, answer(groupNote)}, "budget", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &mockProvider{responses: tc.responses}
			ag := New(p, nil, testLLMConfig(), nil).WithBriefing()
			b := newBudget(t.Context(), ag.limits)
			b.limits.MaxReportAttempts = tc.limit
			result := &Result{display: &presentation{title: "Disk usage", rows: []reading{
				{subject: "worker-a", value: "82", field: "used_percent", selected: true},
				{subject: "worker-b", value: "81", field: "used_percent", selected: true},
			}}}
			got := ag.present(t.Context(), b, testPayload(), result)
			if got != tc.want || b.calls != 0 || b.briefingAttempts != tc.attempts || len(p.requests) != tc.attempts || b.turns != tc.attempts {
				t.Fatalf("status %s requests %d attempts %d calls %d", got, len(p.requests), b.briefingAttempts, b.calls)
			}
			for _, r := range p.requests {
				if len(r.Tools) > 0 || len(r.Messages) != 1 || strings.Contains(r.Messages[0].Content, "[1,99]") {
					t.Errorf("unsafe retry %+v", r)
				}
			}
			if strings.Contains(result.Summary, "Next check") != (tc.want == "accepted") || !strings.Contains(result.Summary, "82%") {
				t.Error(result.Summary)
			}
		})
	}
}

func TestBriefingResourceIdentity(t *testing.T) {
	const data = `{"tables":[{"columns":["device","host","_field","_value"],"rows":[["disk-a","worker-a","used_percent",88.371],["disk-b","worker-b","used_percent",87.182]]}]}`
	var e evidence
	if e.record(llm.ToolCall{Name: "monitor__query"}, &llm.ToolResult{Content: data}) != "recorded" {
		t.Fatal("missing evidence")
	}
	const draft = `{"findings":[{"id":"a","value_ref":"s1#/tables/0/rows/0/3","subject_ref":"s1#/tables/0/rows/0/0"},{"id":"b","value_ref":"s1#/tables/0/rows/1/3"}],"summary_ids":["a","b"]}`
	r, err := e.validateReport(draft, 1, "Partition usage")
	if err != nil {
		t.Fatal(err)
	}
	r.display.render(testPayload(), r, analystNote{})
	for _, v := range []string{"`worker-a` · used · **88.37%**", "`worker-b` · used · **87.18%**"} {
		if !strings.Contains(r.Summary, v) {
			t.Error(r.Summary)
		}
	}
	if !strings.Contains(r.Report, "disk-a") || !strings.Contains(r.Findings[0], "device=disk-a") {
		t.Error(r.Report)
	}
	src := e.sources[0]
	src.visible = map[selection]bool{{path: "/tables/0/rows/0/3"}: true, {path: "/tables/0/rows/1/1"}: true}
	item, err := e.directFact(finding{Value: "s1#/tables/0/rows/0/3"})
	if err != nil || item.display.subject != "" {
		t.Fatalf("exposed hidden or unrelated label %+v %v", item.display, err)
	}
}

func TestBriefingPreservesExplicitSubject(t *testing.T) {
	var e evidence
	const data = `{"data":[{"metric":{"instance":"exporter","service":"checkout"},"value":[123,"12"]},{"metric":{"instance":"<@everyone>"},"value":[123,"13"]}]}`
	e.record(llm.ToolCall{Name: "query_prometheus"}, &llm.ToolResult{Content: data})
	for _, tc := range []struct{ value, subject, want string }{
		{"s1#/data/0/value/1", "s1#/data/0/metric/service", "checkout"},
		{"s1#/data/0/value/1", "", "exporter"},
		{"s1#/data/1/value/1", "", ""},
	} {
		item, err := e.directFact(finding{Value: tc.value, Subject: tc.subject})
		if err != nil || item.display.subject != tc.want {
			t.Fatalf("got %+v %v", item.display, err)
		}
	}
}

func TestBriefingResourceScope(t *testing.T) {
	if supportedScope("Storage usage", "Grafana flagged elevated usage on the main volume.") ||
		supportedScope("Domain errors", "Grafana flagged the main service.") ||
		!supportedScope("Secondary filesystem usage", "Grafana flagged the secondary filesystem.") {
		t.Fatal("resource role did not match the alert")
	}
}
