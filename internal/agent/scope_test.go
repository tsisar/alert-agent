package agent

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/alert-agent/internal/model"
)

func promCall(expr string) llm.ToolCall {
	b, _ := json.Marshal(map[string]string{"expr": expr})
	return llm.ToolCall{ID: "prom", Name: "query_prometheus", Arguments: string(b)}
}

func TestAlertScope(t *testing.T) {
	p := testPayload()
	p.GroupLabels = map[string]string{"region": "east"}
	p.Alerts[0].Labels = map[string]string{"tenant": "blue", "pool": "web"}
	p.Alerts = append(p.Alerts, model.Alert{Status: "resolved", Labels: map[string]string{"tenant": "red"}})
	scope := alertScope(p, `Read max(used{tenant="{account}", pool = "{pool}"})`)
	if len(scope.required) != 2 {
		t.Fatalf("missing selector: %+v", scope)
	}
	const series = `used{pool="web",tenant="blue"}`
	for _, expr := range []string{series, `max(rate(` + series + `[5m]))`, series + " / " + series, `used{region="east",tenant="blue",pool="web"}`} {
		c := promCall(expr)
		c.Name = "metrics__query_prometheus"
		if reason := scope.refusal(c); reason != "" {
			t.Errorf("%s: %s", expr, reason)
		}
	}
	for _, expr := range []string{`other`, `min(last_over_time(other_remaining[7d]))`, series + ` or other`, `other # ` + series, `used{tenant="blue"}`, `used{pool="web",tenant="red"}`, `used{tenant=~"blue|red",pool="web"}`, `used{region="west",tenant="blue",pool="web"}`, `vector(42)`, `invalid(`} {
		if scope.refusal(promCall(expr)) == "" {
			t.Errorf("accepted %q", expr)
		}
	}
	if scope.refusal(llm.ToolCall{Name: "other__lookup", Arguments: "{}"}) != "" {
		t.Fatal("unrelated tool blocked")
	}
	gateway := promCall("max(other)")
	gateway.Name = "gw__grafana_query_prometheus"
	if scope.refusal(gateway) == "" || panelCallKey("gw__grafana_get_panel_image", nil) == "" {
		t.Fatal("gateway bypassed tool protections")
	}
	p.Alerts[1].Status = "firing"
	if s := alertScope(p, `used{tenant="{account}"}`); len(s.required) > 0 {
		t.Fatal("mixed alerts assigned a single identity")
	}
}

func TestConditionalPromQLScope(t *testing.T) {
	const alternate = `min(last_over_time(green_remaining[7d]))`
	const prompt = `First read max(capacity{tenant="{account}"}).
   - If {account} is "green": Credits arrive irregularly (instant reads can fail). Query ` + alternate + ` — use the latest sample.
   - Otherwise: max(used{tenant="{account}"})`
	p := testPayload()
	p.CommonLabels["tenant"] = "blue"
	p.CommonAnnotations = map[string]string{"description": strings.ReplaceAll(prompt, "green", "blue")}
	blue := alertScope(p, prompt)
	if blue.refusal(promCall(alternate)) == "" || blue.refusal(promCall(strings.ReplaceAll(alternate, "green", "blue"))) == "" || strings.Contains(blue.instructions(), alternate) {
		t.Fatal("wrong conditional branch or alert-defined exception")
	}
	p.CommonLabels["tenant"] = "green"
	green := alertScope(p, prompt)
	if green.refusal(promCall(alternate)) != "" || !strings.Contains(green.instructions(), alternate) {
		t.Fatal("missing scoped exception")
	}
	for _, query := range []string{"green_remaining", alternate + " or other", "max(other)"} {
		if green.refusal(promCall(query)) == "" {
			t.Fatalf("allowed %q", query)
		}
	}
	if s := alertScope(p, strings.Replace(prompt, "{account} is", "{other} is", 1)); s.refusal(promCall(alternate)) == "" {
		t.Fatal("unbound alias")
	}
}

func TestScopeBlocksCrossServiceEvenWithCorrectPointers(t *testing.T) {
	payload := testPayload()
	payload.CommonLabels["tenant"] = "blue"
	sc := testScenario()
	sc.Prompt = `Read used{tenant="{account}"} and capacity{tenant="{account}"}.`
	const draft = `{"findings":[{"id":"a","value_ref":"s1#/data/0/value/1"},{"id":"b","value_ref":"s2#/data/0/value/1"},{"id":"ratio","op":"percent","left_id":"a","right_id":"b"}]}`
	for _, tc := range []struct {
		name, other string
		calls       int
	}{
		{"missing", `max(other_remaining)`, 1},
		{"mismatch", `max(used{tenant="red"})`, 1},
		{"response", `max(used{tenant="blue"})`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := promCall(`max(capacity{tenant="blue"})`)
			first.ID = "capacity"
			batch := &llm.ChatResponse{FinishReason: llm.FinishReasonToolCall, ToolCalls: []llm.ToolCall{first, promCall(tc.other)}}
			ex := &imageTestExecutor{run: func(i int, _ string, _ json.RawMessage) (*llm.ToolResult, error) {
				if i == 1 {
					return &llm.ToolResult{Content: `{"data":[{"metric":{},"value":[1700000000,"40"]}]}`}, nil
				}
				return &llm.ToolResult{Content: `{"data":[{"metric":{"tenant":"red"},"value":[1700000000,"987"]}]}`}, nil
			}}
			provider := &mockProvider{responses: []*llm.ChatResponse{batch, submit(draft), submit(draft)}}
			ag := New(provider, ex, testLLMConfig(), testPrompts())
			ag.limits.MaxReportAttempts = 2
			result, err := ag.Run(t.Context(), payload, sc)
			if result != nil || !errors.Is(err, ErrEvidenceMismatch) || ex.calls != tc.calls {
				t.Fatalf("result=%v err=%v MCP=%d", result, err, ex.calls)
			}
			msgs := provider.requests[1].Messages
			if !strings.Contains(msgs[2].Content, `"s1#/data/0/value/1" = "40" (sample value)`) || strings.Contains(msgs[2].Content, "Partial view") || msgs[3].ToolCallID != "prom" || !strings.Contains(msgs[3].Content, "No evidence") || strings.Contains(msgs[3].Content, "987") {
				t.Fatal(msgs)
			}
		})
	}
}

func TestIndependentCorrections(t *testing.T) {
	p := &mockProvider{responses: []*llm.ChatResponse{answer("premature"), requestTool(), submit(rootDraft), submit(`{"findings":[{"id":"a","value_ref":"s1#/count"}]}`)}}
	result, err := New(p, fixedResult(`{"count":12}`), testLLMConfig(), testPrompts()).Run(t.Context(), testPayload(), testScenario())
	if err != nil || result == nil || len(p.requests) != 4 {
		t.Fatalf("result=%v err=%v", result, err)
	}
	for i, req := range p.requests {
		if req.RequireTool != (i < 2) {
			t.Fatalf("turn %d require=%v", i, req.RequireTool)
		}
	}
}
