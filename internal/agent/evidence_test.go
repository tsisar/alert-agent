package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tsisar/alert-agent/internal/llm"
)

func TestNoEvidence(t *testing.T) {
	for _, input := range []string{"", "  ", "null", "[]", "{}", "No Data", "error: HTTP 503",
		`{"isError":true,"value":97}`, `{"error":"timeout 97"}`, `{"success":false,"data":[97]}`,
		`{"status":"success","elapsed":97,"data":{"resultType":"vector","result":[]}}`,
		`{"result":{"items":[],"total":97}}`} {
		var e evidence
		e.record(llm.ToolCall{ID: "test"}, &llm.ToolResult{Content: input})
		if len(e.sources) != 0 || len(e.numbers) != 0 {
			t.Errorf("counted %q as evidence: %+v", input, e)
		}
	}
}

func TestVerifiedArithmetic(t *testing.T) {
	for _, tc := range []struct {
		op, left, right string
		places          int
		want            string
	}{
		{"add", "7", "3", 0, "10"}, {"sub", "3", "7", 1, "-4.0"}, {"mul", "-4", "7", 0, "-28"},
		{"div", "7", "3", 2, "2.33"}, {"percent", "3", "7", 1, "42.9"}, {"round", "1.005", "", 2, "1.01"},
		{"add", "9007199254740993", "7", 0, "9007199254741000"}, {"div", "2e3", "-4", 0, "-500"},
		{"round", "3", "7", 0, ""}, {"div", "3", "0", 1, ""}, {"unknown", "7", "3", 0, ""},
		{"mul", "2", "", 0, ""}, {"round", "2", "", 10, ""}, {"round", "1/2", "", 0, ""},
		{"round", "1e9999999", "", 0, ""}, {"round", "NaN", "", 0, ""}, {"round", "1,234", "", 0, ""},
	} {
		got, err := calculate(tc.op, tc.left, tc.right, tc.places)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("%+v = %q, %v", tc, got, err)
		}
	}
}

const rootDraft = `{"findings":[{"id":"a","value_ref":"s1#"}]}`

func requestTool() *llm.ChatResponse {
	return &llm.ChatResponse{FinishReason: llm.FinishReasonToolCall, ToolCalls: []llm.ToolCall{{ID: "t", Name: "query_prometheus", Arguments: `{"example":97}`}}}
}

func answer(text string) *llm.ChatResponse {
	return &llm.ChatResponse{FinishReason: llm.FinishReasonStop, Content: text}
}

func TestRunEvidenceBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, input     string
		responses       []*llm.ChatResponse
		wantErr         error
		report, summary string
	}{
		{"empty vector", `{"data":{"result":[]}}`, []*llm.ChatResponse{answer("CPU 97%"), answer("CPU 97%")}, ErrNoEvidence, "", ""},
		{"invented", `{"value":54.45}`, []*llm.ChatResponse{answer("CPU 97%"), answer("CPU 97%")}, ErrInvalidReport, "", ""},
		{"correction", `{"value":54.45}`, []*llm.ChatResponse{answer("CPU 97%"), answer(`{"findings":[{"id":"a","value_ref":"s1#/value"}]}`)}, nil, "value=54.45", "HighCPU — value=54.45 (time unknown)"},
		{"summary drift", `{"value":[1775549387,"54.45"]}`, []*llm.ChatResponse{answer(`{"findings":[{"id":"a","value_ref":"s1#/value/1"}]}`), answer("CRITICAL CPU 97%")}, nil, "value=54.45 @ 1775549387", "HighCPU — value=54.45 @ 1775549387"},
		{"arithmetic", `[12,5]`, []*llm.ChatResponse{answer(`{"findings":[{"id":"a","value_ref":"s1#/0"},{"id":"b","value_ref":"s1#/1"},{"id":"c","op":"div","left_id":"a","right_id":"b","places":1}]}`)}, nil, "div(0=12, 1=5) = 2.4", "HighCPU — 0=12 (time unknown)"},
		{"truncated twice", `[54.45]`, []*llm.ChatResponse{{Content: "CPU 54.45%", FinishReason: "length"}, {Content: rootDraft, FinishReason: "length"}}, ErrIncompleteReport, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &mockProvider{responses: append([]*llm.ChatResponse{requestTool()}, tc.responses...)}
			ex := &imageTestExecutor{run: func(int, string, json.RawMessage) (*llm.ToolResult, error) {
				return &llm.ToolResult{Content: tc.input}, nil
			}}
			ag := New(p, ex, testLLMConfig(), testPrompts()).WithReferenceTime(time.Unix(1775549400, 0))
			ag.limits.MaxReportAttempts = 2
			payload := testPayload()
			payload.Alerts[0].Values = map[string]float64{"B": 97}
			payload.CommonAnnotations = map[string]string{"description": "Old value 97%"}
			result, err := ag.Run(context.Background(), payload, testScenario())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("unexpected error %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				if result != nil {
					t.Fatalf("rejected content leaked: %v", result)
				}
				return
			}
			if !strings.Contains(result.Report, tc.report) || result.Summary != tc.summary {
				t.Errorf("got %+v", result)
			}
			if tc.name == "summary drift" && p.calls != 2 {
				t.Error("unexpected summary call")
			}
		})
	}
}

func TestRunBudgetStillValidates(t *testing.T) {
	for _, tc := range []struct {
		content string
		want    error
	}{{`{"usage":97}`, ErrInvalidReport}, {"CPU 97%", ErrInvalidReport}} {
		p := &mockProvider{}
		for i := range maxIterations {
			call := requestTool()
			call.ToolCalls[0].Arguments = fmt.Sprintf(`{"step":%d}`, i)
			p.responses = append(p.responses, call)
		}
		ag := New(p, &mockExecutor{tools: testTools}, testLLMConfig(), testPrompts())
		for range ag.limits.MaxReportAttempts {
			p.responses = append(p.responses, answer(tc.content))
		}
		result, err := ag.Run(context.Background(), testPayload(), testScenario())
		if result != nil || !errors.Is(err, tc.want) || p.calls != maxIterations+ag.limits.MaxReportAttempts || len(p.requests[maxIterations].Tools) != 0 {
			t.Fatalf("result=%v err=%v", result, err)
		}
	}
}

func TestStatusNotificationVerification(t *testing.T) {
	for _, tc := range []struct {
		reason, response, want string
		calls                  int
	}{
		{"Paused", "RESOLVED HighCPU back to normal", "PAUSED HighCPU", 1},
		{"NoData", "", "RESOLVED HighCPU — no data. Recovery is unconfirmed.", 0},
		{"", "RESOLVED HighCPU at 97%", "RESOLVED HighCPU", 1},
		{"", "RESOLVED HighCPU on node-2", "RESOLVED HighCPU on node-2", 1},
	} {
		p := &mockProvider{responses: []*llm.ChatResponse{answer(tc.response)}}
		ag := New(p, nil, testLLMConfig(), testPrompts())
		payload := testPayload()
		payload.Status = "resolved"
		payload.Alerts[0].Annotations["grafana_state_reason"] = tc.reason
		payload.Alerts[0].Labels["host"] = "node-2"
		payload.Alerts[0].Values = map[string]float64{"B": 97}
		got, err := ag.Notify(context.Background(), payload, "notify")
		if err != nil || got != tc.want || p.calls != tc.calls {
			t.Errorf("reason %s: %q, %v, calls=%d", tc.reason, got, err, p.calls)
		}
	}
}

func TestEvidenceDoesNotCrossInvestigations(t *testing.T) {
	p := &mockProvider{responses: []*llm.ChatResponse{
		requestTool(), answer(rootDraft),
		requestTool(), answer(rootDraft), answer(rootDraft),
	}}
	ex := &imageTestExecutor{run: func(call int, _ string, _ json.RawMessage) (*llm.ToolResult, error) {
		if call == 1 {
			return &llm.ToolResult{Content: "97"}, nil
		}
		return &llm.ToolResult{Content: `{"other":12}`}, nil
	}}
	ag := New(p, ex, testLLMConfig(), testPrompts())
	ag.limits.MaxReportAttempts = 2
	for _, want := range []error{nil, ErrEvidenceMismatch} {
		if _, err := ag.Run(context.Background(), testPayload(), testScenario()); !errors.Is(err, want) {
			t.Fatalf("err=%v want=%v", err, want)
		}
	}
}

func TestEvidenceProvenance(t *testing.T) {
	var e evidence
	call := llm.ToolCall{ID: "same-id", Name: "warehouse__read", Arguments: `{"snapshot":"current"}`}
	result := &llm.ToolResult{Content: `{"items":[{"group":"first","a/b~":12},{"group":"second","a/b~":12}]}`}
	before := time.Now()
	if got := e.record(call, result); got != "recorded" {
		t.Fatal(got)
	}
	call.Arguments = "{}"
	result.Content = "currently 12"
	e.record(call, result)
	refs := e.numbers["12"]
	if len(refs) != 3 || refs[0].path != "/items/0/a~1b~0" || refs[1].path != "/items/1/a~1b~0" || refs[2].offset != 10 {
		t.Fatalf("missing sources: %+v", refs)
	}
	first := refs[0].source
	if first == refs[2].source || first.call.ID != "same-id" || first.call.Name != "warehouse__read" || first.call.Arguments == call.Arguments || !strings.Contains(first.content, "first") || first.receivedAt.Before(before) || first.receivedAt.After(time.Now()) {
		t.Fatalf("bad observation: %+v", first)
	}
}

func TestObservationLimitsAreAtomic(t *testing.T) {
	e := evidence{count: maxEvidenceNumbers - 1}
	if got := e.record(llm.ToolCall{}, &llm.ToolResult{Content: "[12,34]"}); got != "limit" || len(e.sources) != 0 || len(e.numbers) != 0 {
		t.Fatalf("partial index: %s", got)
	}
	if got := e.record(llm.ToolCall{}, &llm.ToolResult{Content: "56"}); got != "recorded" {
		t.Fatal(got)
	}
	if got := e.record(llm.ToolCall{}, &llm.ToolResult{Content: "78"}); got != "limit" || len(e.numbers["56"]) != 1 {
		t.Fatal(got)
	}
}
