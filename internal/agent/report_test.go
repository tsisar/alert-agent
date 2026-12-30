package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tsisar/alert-agent/internal/llm"
)

const services = `[{"service":"api","cpu_percent":12},{"service":"worker","cpu_percent":95}]`
const serviceDraft = `{"findings":[{"id":"a","subject_ref":"s1#/0/service","value_ref":"s1#/0/cpu_percent"},{"id":"b","subject_ref":"s1#/1/service","value_ref":"s1#/1/cpu_percent"}],"summary_ids":["a"],"hypotheses":[{"text":"Possible contention","finding_ids":["b"]}],"missing":["Baseline unavailable"]}`

func submit(draft string) *llm.ChatResponse {
	return &llm.ChatResponse{FinishReason: llm.FinishReasonToolCall, ToolCalls: []llm.ToolCall{{ID: "finish", Name: submitReport, Arguments: draft}}}
}

func TestReportCorrectionAndSummary(t *testing.T) {
	wrong := strings.Replace(serviceDraft, "/0/cpu_percent", "/1/cpu_percent", 1)
	p := &mockProvider{responses: []*llm.ChatResponse{requestTool(), submit(wrong), submit(serviceDraft)}}
	ex := &imageTestExecutor{run: func(_ int, name string, _ json.RawMessage) (*llm.ToolResult, error) {
		if name == submitReport {
			t.Fatal("local submission was sent to MCP")
		}
		return &llm.ToolResult{Content: services}, nil
	}}
	result, err := New(p, ex, testLLMConfig(), testPrompts()).Run(context.Background(), testPayload(), testScenario())
	if err != nil {
		t.Fatal(err)
	}
	if p.calls != 3 || ex.calls != 1 || result.Summary != "HighCPU — service=api · cpu_percent=12 (time unknown)" {
		t.Fatalf("unexpected calls %d/%d or summary %q", p.calls, ex.calls, result.Summary)
	}
	for _, want := range []string{"service=worker · cpu_percent=95", "s1#/1/cpu_percent", "Hypotheses (unverified)", "Possible contention", "[2]", "Missing evidence"} {
		if !strings.Contains(result.Report, want) {
			t.Errorf("missing %q in %s", want, result.Report)
		}
	}
	req := p.requests[2]
	correction := req.Messages[len(req.Messages)-1].Content
	if !strings.Contains(correction, "findings[0]") || !strings.Contains(correction, "same record") || strings.Contains(correction, "cpu_percent") {
		t.Fatalf("correction: %s", correction)
	}
	if req.Tools[len(req.Tools)-1].Name != submitReport {
		t.Fatal("missing submission tool")
	}
}

func TestRejectUnboundClaims(t *testing.T) {
	var e evidence
	for _, data := range []string{services, `{"status":"success","total":95,"data":[{"value":12},{"isError":true,"value":95}]}`} {
		e.record(llm.ToolCall{ID: "duplicate"}, &llm.ToolResult{Content: data})
	}
	for _, draft := range []string{
		"api CPU 95%", "api latency 12ms", "A memory leak caused the incident",
		serviceDraft + "{}", `{"findings":[]}`,
		strings.Replace(serviceDraft, "/0/cpu_percent", "/1/cpu_percent", 1),
		strings.Replace(serviceDraft, "s1#/0/service", "s2#/data/0/value", 1),
		strings.Replace(serviceDraft, `"id":"a"`, `"id":"a","unit":"ms"`, 1),
		strings.Replace(serviceDraft, `"id":"a"`, `"id":"b"`, 1),
		strings.Replace(serviceDraft, `"summary_ids":["a"]`, `"summary_ids":["x"]`, 1),
		strings.Replace(serviceDraft, "Possible contention", "CPU 95%", 1),
		strings.Replace(serviceDraft, "Baseline unavailable", "value ９７", 1),
		strings.Replace(serviceDraft, `"finding_ids":["b"]`, `"finding_ids":["x"]`, 1),
		strings.Replace(serviceDraft, `"summary_ids"`, `"summary":"API 95%", "summary_ids"`, 1),
		`{"findings":[{"id":"a","value_ref":"s2#/total"}]}`,
		`{"findings":[{"id":"a","value_ref":"s2#/data/1/value"}]}`,
		`{"findings":[{"id":"a","value_ref":"s2#/data"}]}`,
		`{"findings":[{"id":"a","value_ref":"s3#/data/0/value"}]}`,
		`{"findings":[{"id":"a","value_ref":"s1#/0/cpu_percent"},{"id":"b","op":"div","left_id":"a","right_id":"x"}]}`,
	} {
		if res, err := e.validateReport(draft, 1, "alert"); err == nil || res != nil {
			t.Errorf("accepted %s", draft)
		}
	}
}

func TestReportReferences(t *testing.T) {
	var e evidence
	for _, s := range []string{
		`{"data":{"result":[{"metric":{"pod":"api"},"values":[[111,"12"],[222,"95"]]},{"metric":{"pod":"worker"},"value":[333,"95"]}]}}`,
		`{"items":[{"group":"foo","a/b~":9007199254740993,"unit":"bytes"},{"group":"foo","a/b~":9,"unit":"ms"}]}`,
		"first line\nsecond line\nthird line",
	} {
		e.record(llm.ToolCall{Name: "read"}, &llm.ToolResult{Content: s})
	}
	for _, tc := range []struct{ draft, want string }{
		{`{"findings":[{"id":"a","subject_ref":"s1#/data/result/0/metric/pod","value_ref":"s1#/data/result/0/values/1/1"}]}`, "pod=api · values=95 @ 222"},
		{`{"findings":[{"id":"a","subject_ref":"s1#/data/result/1/metric/pod","value_ref":"s1#/data/result/0/values/1/1"}]}`, ""},
		{`{"findings":[{"id":"a","subject_ref":"s2#/items/0/group","value_ref":"s2#/items/0/a~1b~0"}]}`, "group=foo · a/b~=9007199254740993 bytes"},
		{`{"findings":[{"id":"a","value_ref":"s2#/items/0/a~1b~0"},{"id":"b","value_ref":"s2#/items/1/a~1b~0"},{"id":"c","op":"add","left_id":"a","right_id":"b"}]}`, ""},
		{`{"findings":[{"id":"a","value_ref":"s3#","line":2}]}`, "read=second line"},
		{`{"findings":[{"id":"a","value_ref":"s3#","line":4}]}`, ""},
	} {
		res, err := e.validateReport(tc.draft, 1, "alert")
		if tc.want == "" {
			if !errors.Is(err, ErrEvidenceMismatch) {
				t.Errorf("expected mismatch, got %v", err)
			}
			continue
		}
		if err != nil || !strings.Contains(res.Report, tc.want) || !strings.Contains(res.Summary, tc.want) {
			t.Errorf("want %q got %+v, %v", tc.want, res, err)
		}
	}
}

func TestMixedSubmissionAndSkippedCalls(t *testing.T) {
	batch := submit(rootDraft)
	for i := 1; i <= 11; i++ {
		batch.ToolCalls = append(batch.ToolCalls, llm.ToolCall{ID: fmt.Sprintf("call-%d", i), Name: "query_prometheus", Arguments: fmt.Sprintf(`{"step":%d}`, i)})
	}
	p := &mockProvider{responses: []*llm.ChatResponse{batch, submit(rootDraft)}}
	ex := &imageTestExecutor{run: func(i int, name string, _ json.RawMessage) (*llm.ToolResult, error) {
		if name == submitReport {
			t.Fatal("forwarded a local call")
		}
		if i == 1 {
			return &llm.ToolResult{Content: `{"data":[],"total":97}`}, nil
		}
		return &llm.ToolResult{Content: "ok"}, nil
	}}
	_, err := New(p, ex, testLLMConfig(), testPrompts()).Run(context.Background(), testPayload(), testScenario())
	if err != nil || ex.calls != 10 {
		t.Fatalf("calls %d, error %v", ex.calls, err)
	}
	results := map[string]string{}
	for _, m := range p.requests[1].Messages {
		if m.Role == llm.RoleTool {
			results[m.ToolCallID] = m.Content
		}
	}
	if len(results) != 12 || !strings.Contains(results["finish"], "deferred") || !strings.Contains(results["call-11"], "skipped") || strings.Contains(results["call-1"], "97") || results["call-2"] != "Evidence s1\nok" {
		t.Fatalf("results %+v", results)
	}
}
