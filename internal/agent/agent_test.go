package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tsisar/alert-agent/internal/config"
	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/alert-agent/internal/model"
	"github.com/tsisar/alert-agent/internal/scenario"
	"github.com/tsisar/alert-agent/internal/storage"
)

type mockProvider struct {
	responses []*llm.ChatResponse
	calls     int
	requests  []*llm.ChatRequest
}

func (m *mockProvider) ChatCompletion(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	m.requests = append(m.requests, req)
	if m.calls >= len(m.responses) {
		return nil, fmt.Errorf("unexpected call %d", m.calls)
	}
	resp := m.responses[m.calls]
	m.calls++
	return resp, nil
}

func testPayload() *model.WebhookPayload {
	return &model.WebhookPayload{
		Receiver: "test",
		Status:   "firing",
		Alerts: []model.Alert{
			{
				Status:      "firing",
				Labels:      map[string]string{"alertname": "HighCPU"},
				Annotations: map[string]string{"summary": "CPU is high"},
				Fingerprint: "abc123",
			},
		},
		CommonLabels: map[string]string{"alertname": "HighCPU"},
		GroupKey:     "test-group",
		Title:        "[FIRING:1] HighCPU",
		State:        "alerting",
	}
}

func testScenario() *scenario.Scenario {
	return &scenario.Scenario{
		Name:     "test",
		Prompt:   "Investigate CPU usage.",
		Timeout:  scenario.Duration{Duration: 2 * time.Minute},
		Priority: "high",
		Channels: scenario.Channels{Telegram: "-100123"},
	}
}

func testLLMConfig() config.LLMConfig {
	return config.LLMConfig{MaxTokens: 1024}
}

type mockPromptRepo struct {
	prompts *storage.PromptSet
}

func (m *mockPromptRepo) Get(key string) (string, error) {
	switch key {
	case "system":
		return m.prompts.System, nil
	case "summary":
		return m.prompts.Summary, nil
	case "resolved":
		return m.prompts.Resolved, nil
	case "paused":
		return m.prompts.Paused, nil
	}
	return "", fmt.Errorf("unknown key: %s", key)
}

func (m *mockPromptRepo) GetAll() (*storage.PromptSet, error) {
	cp := *m.prompts
	return &cp, nil
}

func (m *mockPromptRepo) Set(string, string) error { return nil }
func (m *mockPromptRepo) Invalidate()              {}

func testPrompts() storage.PromptRepository {
	return &mockPromptRepo{
		prompts: &storage.PromptSet{
			System:   "You are a test agent.",
			Summary:  "Summarize:\n",
			Resolved: "RESOLVED test.\n\nAlert data:\n",
			Paused:   "PAUSED test.\n\nAlert data:\n",
		},
	}
}

func TestRun_NoTools(t *testing.T) {
	for _, scTools := range [][]string{nil, {"missing"}} {
		p := &mockProvider{}
		sc := testScenario()
		sc.Tools = scTools
		executor := &mockExecutor{}
		if len(scTools) > 0 {
			executor.tools = testTools
		}
		ag := New(p, executor, testLLMConfig(), testPrompts())
		result, err := ag.Run(context.Background(), testPayload(), sc)
		if result != nil || !errors.Is(err, ErrNoEvidence) || len(p.requests) != 0 {
			t.Fatalf("unexpected result %v, error %v, requests %d", result, err, len(p.requests))
		}
	}
}

func TestRun_ToolUseLoop(t *testing.T) {
	provider := &mockProvider{
		responses: []*llm.ChatResponse{
			{
				FinishReason: llm.FinishReasonToolCall,
				ToolCalls: []llm.ToolCall{
					{ID: "call_1", Name: "query_prometheus", Arguments: `{"query":"up"}`},
				},
			},
			{
				Content:      rootDraft,
				FinishReason: llm.FinishReasonStop,
			},
		},
	}
	executor := &mockExecutor{tools: testTools}

	ag := New(provider, executor, testLLMConfig(), testPrompts())
	result, err := ag.Run(context.Background(), testPayload(), testScenario())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Report, "query_prometheus=called:query_prometheus") {
		t.Fatalf("unexpected report: %q", result.Report)
	}
	if provider.calls != 2 {
		t.Fatalf("expected 2 LLM calls, got %d", provider.calls)
	}

	secondReq := provider.requests[1]
	foundToolMsg := false
	for _, msg := range secondReq.Messages {
		if msg.Role == llm.RoleTool && msg.ToolCallID == "call_1" {
			foundToolMsg = true
			if msg.Content != "Evidence s1\ncalled:query_prometheus" {
				t.Fatalf("unexpected tool result: %q", msg.Content)
			}
		}
	}
	if !foundToolMsg {
		t.Fatal("tool result message not found in second request")
	}
}

func TestRun_MultipleToolCalls(t *testing.T) {
	provider := &mockProvider{
		responses: []*llm.ChatResponse{
			{
				FinishReason: llm.FinishReasonToolCall,
				ToolCalls: []llm.ToolCall{
					{ID: "call_1", Name: "query_prometheus", Arguments: `{}`},
					{ID: "call_2", Name: "get_panel_image", Arguments: `{}`},
				},
			},
			{
				Content:      rootDraft,
				FinishReason: llm.FinishReasonStop,
			},
		},
	}
	executor := &mockExecutor{tools: testTools}

	ag := New(provider, executor, testLLMConfig(), testPrompts())
	result, err := ag.Run(context.Background(), testPayload(), testScenario())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Report, "query_prometheus=called:query_prometheus") {
		t.Fatalf("unexpected report: %q", result.Report)
	}

	secondReq := provider.requests[1]
	toolResults := 0
	for _, msg := range secondReq.Messages {
		if msg.Role == llm.RoleTool {
			toolResults++
		}
	}
	if toolResults != 2 {
		t.Fatalf("expected 2 tool results, got %d", toolResults)
	}
}

func TestRun_Timeout(t *testing.T) {
	p := &mockProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ag := New(p, &mockExecutor{tools: testTools}, testLLMConfig(), testPrompts())
	result, err := ag.Run(ctx, testPayload(), testScenario())
	if result != nil || !errors.Is(err, context.Canceled) || len(p.requests) != 0 {
		t.Fatalf("unexpected result %v, error %v, requests %d", result, err, len(p.requests))
	}
}

type timeoutAfterPanel struct{ t *testing.T }

func (p timeoutAfterPanel) ChatCompletion(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	if len(req.Messages) == 1 {
		return &llm.ChatResponse{FinishReason: llm.FinishReasonToolCall, ToolCalls: []llm.ToolCall{{ID: "panel", Name: "get_panel_image", Arguments: "{}"}}, Thinking: []llm.ThinkingBlock{{Signature: "signed"}}}, nil
	}
	if len(req.Messages[1].Thinking) != 1 || req.Messages[1].Thinking[0].Signature != "signed" {
		p.t.Fatal("lost provider signature")
	}
	return nil, context.DeadlineExceeded
}

func TestRun_TimeoutKeepsImages(t *testing.T) {
	for _, send := range []bool{false, true} {
		sc := testScenario()
		sc.SendImages = send
		ex := &mockExecutor{tools: testTools, toolImages: map[string][]byte{"get_panel_image": []byte("png")}}
		result, err := New(timeoutAfterPanel{t}, ex, testLLMConfig(), testPrompts()).Run(t.Context(), testPayload(), sc)
		var timeout *TimeoutWithImages
		if result != nil || !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) != send {
			t.Fatalf("result=%v err=%v", result, err)
		}
		if send && (len(timeout.Images) != 1 || string(timeout.Images[0]) != "png") {
			t.Fatal("missing completed image")
		}
	}
}

func TestRun_MaxIterations(t *testing.T) {
	responses := make([]*llm.ChatResponse, maxIterations+1)
	for i := 0; i < maxIterations; i++ {
		responses[i] = &llm.ChatResponse{
			FinishReason: llm.FinishReasonToolCall,
			ToolCalls: []llm.ToolCall{
				{ID: fmt.Sprintf("call_%d", i), Name: "query_prometheus", Arguments: fmt.Sprintf(`{"step":%d}`, i)},
			},
		}
	}
	responses[maxIterations] = &llm.ChatResponse{
		Content:      rootDraft,
		FinishReason: llm.FinishReasonStop,
	}

	provider := &mockProvider{responses: responses}
	executor := &mockExecutor{tools: testTools}

	ag := New(provider, executor, testLLMConfig(), testPrompts())
	result, err := ag.Run(context.Background(), testPayload(), testScenario())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Report, "query_prometheus=called:query_prometheus") {
		t.Fatalf("unexpected report: %q", result.Report)
	}
}

func TestRun_ToolFiltering(t *testing.T) {
	provider := &mockProvider{
		responses: []*llm.ChatResponse{
			{
				FinishReason: llm.FinishReasonToolCall,
				ToolCalls:    []llm.ToolCall{{ID: "call_1", Name: "query_prometheus", Arguments: `{}`}},
			},
			{Content: rootDraft, FinishReason: llm.FinishReasonStop},
		},
	}
	executor := &mockExecutor{tools: testTools}

	sc := testScenario()
	sc.Tools = []string{"query_prometheus"}

	ag := New(provider, executor, testLLMConfig(), testPrompts())
	_, err := ag.Run(context.Background(), testPayload(), sc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	req := provider.requests[0]
	if len(req.Tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(req.Tools))
	}
	if req.Tools[0].Name != "query_prometheus" {
		t.Fatalf("expected query_prometheus, got %q", req.Tools[0].Name)
	}
}

func TestRun_CollectsImages(t *testing.T) {
	provider := &mockProvider{
		responses: []*llm.ChatResponse{
			{
				FinishReason: llm.FinishReasonToolCall,
				ToolCalls: []llm.ToolCall{
					{ID: "call_1", Name: "get_panel_image", Arguments: `{}`},
				},
			},
			{
				Content:      "Unsupported screenshot measurement: 97%",
				FinishReason: llm.FinishReasonStop,
			},
		},
	}
	executor := &mockExecutor{
		tools:      testTools,
		toolImages: map[string][]byte{"get_panel_image": []byte("fake-png-data")},
	}

	ag := New(provider, executor, testLLMConfig(), testPrompts())
	result, err := ag.Run(context.Background(), testPayload(), testScenario())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(result.Summary+result.Report, "97") {
		t.Fatal("image capture allowed an invented number")
	}
	if len(result.Images) != 1 {
		t.Fatalf("expected 1 image, got %d", len(result.Images))
	}
	if string(result.Images[0]) != "fake-png-data" {
		t.Fatalf("unexpected image data: %q", result.Images[0])
	}
}

func TestRun_ToolCallError(t *testing.T) {
	for _, name := range []string{"nonexistent_tool", "query_prometheus"} {
		p := &mockProvider{responses: []*llm.ChatResponse{
			{FinishReason: llm.FinishReasonToolCall, ToolCalls: []llm.ToolCall{{ID: "first", Name: name, Arguments: "{}"}}},
			{FinishReason: llm.FinishReasonStop, Content: "CPU 97%"},
			{FinishReason: llm.FinishReasonStop, Content: "CPU 97%"},
		}}
		ag := New(p, &mockExecutor{tools: testTools, failTool: name}, testLLMConfig(), testPrompts())
		result, err := ag.Run(context.Background(), testPayload(), testScenario())
		if !errors.Is(err, ErrNoEvidence) || result != nil {
			t.Fatalf("accepted failed call %s: %v, %v", name, result, err)
		}
		last := p.requests[1].Messages
		if !strings.HasPrefix(last[len(last)-1].Content, "error:") {
			t.Fatalf("missing error response: %v", last)
		}
	}
}

func TestBuildUserMessage(t *testing.T) {
	msg, err := buildUserMessage(testPayload(), testScenario())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(msg) == 0 {
		t.Fatal("empty message")
	}

	for _, expected := range []string{"test", "Investigate CPU usage.", "2m0s", "high"} {
		if !contains(msg, expected) {
			t.Fatalf("message missing %q", expected)
		}
	}
}

func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestRun_NoToolCallsIsCorrectedOnce(t *testing.T) {
	provider := &mockProvider{
		responses: []*llm.ChatResponse{
			{Content: "Quota 300000, usage 299590 (99.86%).", FinishReason: llm.FinishReasonStop},
			{
				FinishReason: llm.FinishReasonToolCall,
				ToolCalls:    []llm.ToolCall{{ID: "call_1", Name: "query_prometheus", Arguments: `{}`}},
			},
			{Content: rootDraft, FinishReason: llm.FinishReasonStop},
			{Content: "Verified summary", FinishReason: llm.FinishReasonStop},
		},
	}
	executor := &mockExecutor{tools: testTools}

	ag := New(provider, executor, testLLMConfig(), testPrompts())
	result, err := ag.Run(context.Background(), testPayload(), testScenario())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Report, "query_prometheus=called:query_prometheus") {
		t.Fatalf("Report = %q, want %q", result.Report, rootDraft)
	}
	if result.Summary != "HighCPU — query_prometheus=called:query_prometheus (time unknown)" {
		t.Fatalf("Summary = %q, want %q", result.Summary, "HighCPU — query_prometheus=called:query_prometheus (time unknown)")
	}

	retry := provider.requests[1].Messages
	last := retry[len(retry)-1]
	if last.Role != llm.RoleUser || !strings.Contains(last.Content, "did not call any tools") {
		t.Fatalf("second request must end with a correction message, got %+v", last)
	}
}

func TestRun_NoToolCallsAfterCorrectionFails(t *testing.T) {
	provider := &mockProvider{
		responses: []*llm.ChatResponse{
			{Content: "Made-up report", FinishReason: llm.FinishReasonStop},
			{Content: "Still made up", FinishReason: llm.FinishReasonStop},
		},
	}
	executor := &mockExecutor{tools: testTools}

	ag := New(provider, executor, testLLMConfig(), testPrompts())
	result, err := ag.Run(context.Background(), testPayload(), testScenario())
	if !errors.Is(err, ErrNoToolCalls) {
		t.Fatalf("err = %v, want ErrNoToolCalls", err)
	}
	if result != nil {
		t.Fatalf("result = %+v, want nil", result)
	}
	if provider.calls != 2 {
		t.Fatalf("LLM calls = %d, want 2", provider.calls)
	}
}

func TestRun_RawJSONReportFails(t *testing.T) {
	jsonReport := "```json\n{\"svc\": \"darkowl\", \"percent\": 99.86}\n```"
	provider := &mockProvider{
		responses: []*llm.ChatResponse{
			{
				FinishReason: llm.FinishReasonToolCall,
				ToolCalls:    []llm.ToolCall{{ID: "call_1", Name: "query_prometheus", Arguments: `{}`}},
			},
			{Content: jsonReport, FinishReason: llm.FinishReasonStop},
			{Content: `{"svc": "darkowl"}`, FinishReason: llm.FinishReasonStop},
		},
	}
	executor := &mockExecutor{tools: testTools}

	ag := New(provider, executor, testLLMConfig(), testPrompts())
	ag.limits.MaxReportAttempts = 2
	_, err := ag.Run(context.Background(), testPayload(), testScenario())
	if !errors.Is(err, ErrInvalidReport) {
		t.Fatalf("err = %v, want ErrInvalidReport", err)
	}
}

func TestSummaryNeverCutsAMeasurement(t *testing.T) {
	summary, err := renderSummary("HighCPU", []string{"a"}, map[string]fact{"a": {text: strings.Repeat("а", 280) + " 97%", scalar: "97"}})
	if err != nil || summary != "HighCPU — see investigation report." {
		t.Fatalf("unexpected summary %q, %v", summary, err)
	}
}

func TestCheckText(t *testing.T) {
	for _, tt := range []struct {
		text string
		want error
	}{
		{"CPU is at 95%.", nil}, {"  ", ErrIncompleteReport}, {`{"percent":99.86}`, ErrRawJSONReport},
		{"```json\n{\"percent\": 99.86}\n```", ErrRawJSONReport},
		{"```\n[1,2]\n```", ErrRawJSONReport}, {"{not json} but a report", nil},
	} {
		if got := checkText(tt.text); !errors.Is(got, tt.want) {
			t.Errorf("checkText(%q)=%v, want %v", tt.text, got, tt.want)
		}
	}
}

func TestTemplatePlaceholder(t *testing.T) {
	tests := []struct {
		text string
		want bool
	}{
		{"CRITICAL <alert name> at 99.86.", true},
		{"Quota of <service_name> is low", true},
		{"<b>CRITICAL</b> darkowl at 99.86%", false},
		{"line one<br>line two", false},
		{"usage < 50 and quota > 10", false},
		{"darkowl quota at 99.86%", false},
	}
	for _, tt := range tests {
		if got := templatePlaceholder.MatchString(tt.text); got != tt.want {
			t.Errorf("templatePlaceholder.MatchString(%q) = %v, want %v", tt.text, got, tt.want)
		}
	}
}
