package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tsisar/alert-agent/internal/config"
	"github.com/tsisar/alert-agent/internal/llm"
)

func readTurn(args string) *llm.ChatResponse {
	return &llm.ChatResponse{FinishReason: llm.FinishReasonToolCall, ToolCalls: []llm.ToolCall{{ID: "t", Name: readEvidence, Arguments: args}}}
}

func fixedResult(body string) *imageTestExecutor {
	return &imageTestExecutor{run: func(int, string, json.RawMessage) (*llm.ToolResult, error) {
		return &llm.ToolResult{Content: body}, nil
	}}
}

func TestLargeEvidenceRecovery(t *testing.T) {
	const row = `{"name":"звичайний","a/b~c":42.0,"unit":"ms"},`
	body := `{"elapsed":98765,"data":[` + strings.Repeat(row, 3000) + `{"name":"target","a/b~c":9007199254740993,"unit":"ms"}]}`
	const draft = `{"findings":[{"id":"a","subject_ref":"s1#/data/3000/name","value_ref":"s1#/data/3000/a~1b~0c"}]}`
	ex := fixedResult(body)
	limits := config.DefaultInvestigation()
	limits.MaxToolCalls = 2
	p := &mockProvider{responses: []*llm.ChatResponse{requestTool(), submit(draft), readTurn(`{"source":"s1","contains":"/3000/"}`), answer(draft)}}
	res, err := New(p, ex, testLLMConfig(), testPrompts()).WithLimits(limits).Run(t.Context(), testPayload(), testScenario())
	if err != nil || ex.calls != 1 || p.calls != 4 || !strings.Contains(res.Report, "name=target · a/b~c=9007199254740993 ms") {
		t.Fatalf("result=%+v error=%v MCP=%d turns=%d", res, err, ex.calls, p.calls)
	}
	req := p.requests[1]
	preview := req.Messages[2].Content
	if len(preview) > limits.MaxToolResultBytes || !utf8.ValidString(preview) || strings.Contains(preview, "target") || strings.Contains(preview, "elapsed") || !strings.Contains(preview, "Next offset=") || req.Tools[len(req.Tools)-2].Name != readEvidence {
		t.Fatalf("invalid preview (%d bytes)", len(preview))
	}
	t.Logf("MCP body %d bytes, first model-facing tool message %d bytes", len(body), len(preview))
	last := p.requests[3]
	if len(last.Tools) != 0 || !strings.Contains(last.Messages[3].Content, "read the exact value") || !strings.Contains(last.Messages[5].Content, `"s1#/data/3000/a~1b~0c" = "9007199254740993"`) {
		t.Fatalf("missing correction or local result")
	}
}

func TestCompactHistoryPreservesEarlierSelection(t *testing.T) {
	body := strings.Repeat("статус рядка\n", 200) + "останній 123.45"
	ex := fixedResult(body)
	draft := `{"findings":[{"id":"a","value_ref":"s1#","line":201}]}`
	turns := []*llm.ChatResponse{requestTool(), requestTool(), requestTool(), submit(draft)}
	for i := range 3 {
		turns[i].ToolCalls[0].Arguments = fmt.Sprintf(`{"i":%d}`, i)
	}
	p := &mockProvider{responses: turns}
	res, err := New(p, ex, testLLMConfig(), testPrompts()).Run(t.Context(), testPayload(), testScenario())
	if err != nil || !strings.Contains(res.Report, "останній 123.45") {
		t.Fatalf("%+v %v", res, err)
	}
	orig, after := p.requests[1].Messages[2], p.requests[3].Messages
	if orig.Content != "Evidence s1\n"+body || len(after[2].Content) > historyBytes || !strings.Contains(after[2].Content, "s1# line 1") || after[2].ToolCallID != orig.ToolCallID || after[4].Content != "Evidence s2\n"+body || after[6].Content != "Evidence s3\n"+body {
		t.Fatal("history mutation or loss of recent batch")
	}
}

func TestEvidencePaging(t *testing.T) {
	var e evidence
	body := strings.Repeat("рядок 12.58\r\n", 500) + strings.Repeat("9", 2049) + "\nкінець 42"
	if e.record(llm.ToolCall{}, &llm.ToolResult{Content: body}) != "recorded" {
		t.Fatal("missing source")
	}
	for _, arg := range []string{`{"source":"s01"}`, `{"source":"s2"}`, `{"source":"s1","offset":-1}`, `{"source":"s1","raw":true}`, `{"source":"s1"}{}`} {
		if _, ok := e.parseQuery(arg); ok {
			t.Fatalf("accepted %s", arg)
		}
	}
	v := evidenceView{src: e.sources[0], query: evidenceQuery{Source: "s1"}, original: true}
	first := v.page(2048)
	n := len(v.shown)
	if n == 0 || !strings.Contains(first, fmt.Sprintf("Next offset=%d.", n)) || len(first) > 2048 {
		t.Fatal(first)
	}
	v.expose()
	v.query.Offset = n
	if !strings.Contains(v.page(2048), fmt.Sprintf("s1# line %d", n+1)) {
		t.Fatal("page skipped an entry")
	}
	line := 502
	f := finding{Value: "s1#", Line: &line}
	if _, err := e.directFact(f); !errors.Is(err, ErrEvidenceMismatch) {
		t.Fatal("hidden line accepted")
	}
	v.query = evidenceQuery{Source: "s1", Contains: "кінець"}
	if page := v.page(2048); !strings.Contains(page, `"s1# line 502" = "кінець 42"`) || strings.Contains(page, "999") {
		t.Fatal(page)
	}
	v.expose()
	if got, err := e.directFact(f); err != nil || got.scalar != "кінець 42" {
		t.Fatalf("%v %v", got, err)
	}
}

func TestTrimPreservesLatestToolBatch(t *testing.T) {
	m := []llm.Message{
		{Role: llm.RoleUser, Content: "alert"},
		{Role: llm.RoleAssistant, ToolCalls: requestTool().ToolCalls},
		{Role: llm.RoleTool, Content: strings.Repeat("before", 600), ToolCallID: "first"},
		{Role: llm.RoleAssistant, ToolCalls: requestTool().ToolCalls},
		{Role: llm.RoleTool, Content: strings.Repeat("latest", 600), ToolCallID: "last"},
		{Role: llm.RoleUser, Content: "finish now"},
	}
	req := &llm.ChatRequest{SystemPrompt: strings.Repeat("system", 60), Messages: m, Tools: []llm.Tool{reportTool()}, MaxTokens: 1000}
	w := contextWindow{overhead: 100}
	limit := estimateTokens(req) + req.MaxTokens + w.overhead - 500
	if err := w.prepare(req, limit); err != nil {
		t.Fatal(err)
	}
	if req.Messages[2].Content == m[2].Content || req.Messages[4].Content != m[4].Content || req.Messages[2].ToolCallID != "first" || estimateTokens(req)+req.MaxTokens+w.overhead > limit {
		t.Fatal("lost latest result or exceeded context")
	}
}

func TestContextLimitIncludesLatestAndFirstTurn(t *testing.T) {
	cfg := testLLMConfig()
	cfg.ContextLimit = cfg.MaxTokens + 1
	p := &mockProvider{}
	ex := fixedResult(strings.Repeat("value 123\n", 900))
	_, err := New(p, ex, cfg, testPrompts()).Run(t.Context(), testPayload(), testScenario())
	if !errors.Is(err, ErrIncompleteReport) || p.calls != 0 {
		t.Fatalf("err=%v calls=%d", err, p.calls)
	}
	cfg.ContextLimit = cfg.MaxTokens + 2400
	p.responses = []*llm.ChatResponse{requestTool(), submit(`{"findings":[{"id":"a","value_ref":"s1#","line":900}]}`), submit(`{"findings":[{"id":"a","value_ref":"s1#","line":1}]}`)}
	res, err := New(p, ex, cfg, testPrompts()).Run(t.Context(), testPayload(), testScenario())
	if err != nil || p.calls != 3 || !strings.Contains(res.Report, "line 1") {
		t.Fatalf("res=%+v err=%v calls=%d", res, err, p.calls)
	}
	for _, req := range p.requests {
		if estimateTokens(req)+cfg.MaxTokens > cfg.ContextLimit {
			t.Fatal("oversized chat")
		}
	}
}

func TestEvidenceReadBudgetAndVisibility(t *testing.T) {
	limits := config.DefaultInvestigation()
	limits.MaxReportAttempts = 1
	limits.MaxToolResultBytes = 2048
	const args = `{"source":"s1","contains":"/200/value"}`
	const draft = `{"findings":[{"id":"a","value_ref":"s1#/200/value","subject_ref":"s1#/200/name"}]}`
	body := "[" + strings.Repeat(`{"name":"other","value":0},`, 200) + `{"name":"hidden","value":42}]`
	ex := fixedResult(body)
	p := &mockProvider{responses: []*llm.ChatResponse{requestTool(), readTurn(args), readTurn(args), readTurn(args), answer(draft)}}
	result, err := New(p, ex, testLLMConfig(), testPrompts()).WithLimits(limits).Run(t.Context(), testPayload(), testScenario())
	if result != nil || !errors.Is(err, ErrEvidenceMismatch) || !strings.Contains(err.Error(), "subject") || ex.calls != 1 {
		t.Fatalf("result=%v err=%v calls=%d", result, err, ex.calls)
	}
	final := p.requests[4]
	if len(final.Tools) != 0 || !strings.Contains(final.Messages[8].Content, "repeated request") || !strings.Contains(final.Messages[4].Content, "/200/value") || strings.Contains(final.Messages[4].Content, "hidden") {
		t.Fatal("local read bypassed filtering or repeat limits")
	}
}

func TestOversizedErrorDoesNotCreateSource(t *testing.T) {
	ex := &imageTestExecutor{run: func(int, string, json.RawMessage) (*llm.ToolResult, error) {
		return nil, errors.New(strings.Repeat("Evidence s1\nmalformed", 1000))
	}}
	p := &mockProvider{responses: []*llm.ChatResponse{requestTool(), answer(rootDraft), answer(rootDraft)}}
	result, err := New(p, ex, testLLMConfig(), testPrompts()).Run(t.Context(), testPayload(), testScenario())
	if result != nil || !errors.Is(err, ErrNoEvidence) || strings.Contains(p.requests[1].Messages[2].Content, "malformed") || len(p.requests[0].Tools) != len(p.requests[1].Tools) {
		t.Fatalf("result=%v err=%v", result, err)
	}
}
