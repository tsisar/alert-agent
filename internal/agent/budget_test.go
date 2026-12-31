package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tsisar/alert-agent/internal/config"
	"github.com/tsisar/alert-agent/internal/llm"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestInvestigationToolCap(t *testing.T) {
	limits := config.DefaultInvestigation()
	limits.MaxToolCalls = 2
	batch := requestTool()
	batch.ToolCalls = append(batch.ToolCalls, llm.ToolCall{Name: "query_prometheus", ID: "last", Arguments: "{}"})
	p := &mockProvider{responses: []*llm.ChatResponse{requestTool(), batch, answer(rootDraft)}}
	ex := &imageTestExecutor{run: func(i int, _ string, _ json.RawMessage) (*llm.ToolResult, error) {
		return &llm.ToolResult{Content: fmt.Sprint(i)}, nil
	}}
	res, err := New(p, ex, testLLMConfig(), testPrompts()).WithLimits(limits).Run(context.Background(), testPayload(), testScenario())
	if err != nil || res == nil || ex.calls != 2 || p.calls != 3 || len(p.requests[2].Tools) != 0 {
		t.Fatalf("calls=%d model=%d err=%v", ex.calls, p.calls, err)
	}
	msgs := p.requests[2].Messages
	if m := msgs[len(msgs)-2]; m.ToolCallID != "last" || !strings.Contains(m.Content, "skipped") {
		t.Fatalf("missing refusal: %+v", m)
	}
}

func TestCumulativeTokensAndFinalValidation(t *testing.T) {
	for _, tc := range []struct {
		draft *llm.ChatResponse
		want  error
	}{
		{answer(rootDraft), nil},
		{answer("97%"), ErrInvalidReport},
		{requestTool(), ErrIncompleteReport},
		{&llm.ChatResponse{FinishReason: "length"}, ErrIncompleteReport},
	} {
		first, second := requestTool(), requestTool()
		first.PromptTokens, first.CompletionTokens = 80, 10
		second.PromptTokens, second.CompletionTokens = 80, 30
		limits := config.DefaultInvestigation()
		limits.MaxTokens = 200
		limits.MaxReportAttempts = 1
		p := &mockProvider{responses: []*llm.ChatResponse{first, second, tc.draft}}
		ex := &imageTestExecutor{run: func(_ int, _ string, _ json.RawMessage) (*llm.ToolResult, error) {
			return &llm.ToolResult{Content: "12"}, nil
		}}
		res, err := New(p, ex, testLLMConfig(), testPrompts()).WithLimits(limits).Run(context.Background(), testPayload(), testScenario())
		if !errors.Is(err, tc.want) || (res != nil) != (err == nil) || ex.calls != 1 || p.calls != 3 || len(p.requests[2].Tools) != 0 {
			t.Fatalf("calls=%d model=%d err=%v want=%v", ex.calls, p.calls, err, tc.want)
		}
	}
}

func TestReportCorrectionsAfterCollectionBudget(t *testing.T) {
	limits := config.DefaultInvestigation()
	first := requestTool()
	first.PromptTokens, first.CompletionTokens = 80, 10
	limits.MaxTokens = 100
	second := answer("invalid")
	second.PromptTokens, second.CompletionTokens = 80, 10
	p := &mockProvider{responses: []*llm.ChatResponse{first, second, answer("invalid"), answer("invalid"), answer("invalid"), answer(rootDraft)}}
	ex := &imageTestExecutor{run: func(_ int, _ string, _ json.RawMessage) (*llm.ToolResult, error) {
		return &llm.ToolResult{Content: "12"}, nil
	}}
	result, err := New(p, ex, testLLMConfig(), testPrompts()).WithLimits(limits).Run(t.Context(), testPayload(), testScenario())
	if err != nil || result == nil || ex.calls != 1 || p.calls != 6 {
		t.Fatalf("calls=%d model=%d err=%v", ex.calls, p.calls, err)
	}
	for _, req := range p.requests[2:] {
		if len(req.Tools) != 0 || req.RequireTool {
			t.Fatal("collection restarted during correction")
		}
	}
}

func TestEstimatedUsageAndNoEvidence(t *testing.T) {
	limits := config.DefaultInvestigation()
	limits.MaxTokens = 1
	p := &mockProvider{responses: []*llm.ChatResponse{requestTool()}}
	ex := &imageTestExecutor{}
	_, err := New(p, ex, testLLMConfig(), testPrompts()).WithLimits(limits).Run(context.Background(), testPayload(), testScenario())
	if !errors.Is(err, ErrNoEvidence) || ex.calls != 0 || p.calls != 1 {
		t.Fatalf("calls=%d model=%d err=%v", ex.calls, p.calls, err)
	}
}

func TestTruncatedResponseIsDiscarded(t *testing.T) {
	cut := requestTool()
	cut.Content = "truncated-draft"
	cut.ToolCalls[0].Arguments = `{"partial":`
	cut.FinishReason = llm.FinishReasonLength
	p := &mockProvider{responses: []*llm.ChatResponse{cut, requestTool(), answer("bad draft"), submit(rootDraft)}}
	ex := &imageTestExecutor{run: func(_ int, _ string, _ json.RawMessage) (*llm.ToolResult, error) {
		return &llm.ToolResult{Content: "ok"}, nil
	}}
	res, err := New(p, ex, testLLMConfig(), testPrompts()).Run(context.Background(), testPayload(), testScenario())
	if err != nil || res == nil || ex.calls != 1 || p.calls != 4 {
		t.Fatalf("err=%v model=%d calls=%d", err, p.calls, ex.calls)
	}
	for _, req := range p.requests[1:] {
		history, _ := json.Marshal(req.Messages)
		if strings.Contains(string(history), "truncated-draft") || strings.Contains(string(history), "partial") || !strings.Contains(string(history), "discarded") {
			t.Fatalf("unexpected history %s", history)
		}
	}
}

func TestRepeatDetectionAndTelemetry(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	p := &mockProvider{}
	for range 2 {
		for _, args := range []string{`{"q":"cpu","a":1}`, `{ "a":1, "q":"cpu" }`, `{"q":"cpu","a":1}`} {
			resp := requestTool()
			resp.ToolCalls[0].Arguments = args
			p.responses = append(p.responses, resp)
		}
		p.responses = append(p.responses, answer(rootDraft))
	}
	ex := &imageTestExecutor{run: func(_ int, _ string, _ json.RawMessage) (*llm.ToolResult, error) {
		return &llm.ToolResult{Content: "12"}, nil
	}}
	ag := New(p, ex, testLLMConfig(), testPrompts()).WithTracing(tp, false)
	for run := range 2 {
		result, err := ag.Run(context.Background(), testPayload(), testScenario())
		if err != nil || result == nil || ex.calls != 2*(run+1) || p.calls != 4*(run+1) {
			t.Fatalf("err=%v calls=%d model=%d", err, ex.calls, p.calls)
		}
		last := p.requests[p.calls-1]
		if len(last.Tools) != 0 || !strings.Contains(last.Messages[len(last.Messages)-2].Content, "repeated request") {
			t.Fatal("missing repeated-call refusal")
		}
	}
	roots := 0
	for _, span := range rec.Ended() {
		if span.Name() != "invoke_agent alert-agent" {
			continue
		}
		roots++
		attrs := map[string]any{}
		for _, kv := range span.Attributes() {
			attrs[string(kv.Key)] = kv.Value.AsInterface()
		}
		if attrs["alert_agent.finalization_reason"] != "repeated" || attrs["alert_agent.repeated_calls_blocked"] != int64(1) || attrs["alert_agent.estimated_usage"] != true || attrs["alert_agent.tool_calls"] != int64(2) {
			t.Fatalf("%v", attrs)
		}
	}
	if roots != 2 {
		t.Fatalf("roots %d", roots)
	}
}

func TestRepeatedRequestsWithNewData(t *testing.T) {
	p := &mockProvider{responses: []*llm.ChatResponse{requestTool(), requestTool(), requestTool(), answer(`{"findings":[{"id":"a","value_ref":"s3#"}]}`)}}
	ex := &imageTestExecutor{run: func(i int, _ string, _ json.RawMessage) (*llm.ToolResult, error) {
		return &llm.ToolResult{Content: fmt.Sprint(i)}, nil
	}}
	res, err := New(p, ex, testLLMConfig(), testPrompts()).Run(context.Background(), testPayload(), testScenario())
	if err != nil || ex.calls != 3 || !strings.Contains(res.Summary, "=3") {
		t.Fatalf("result=%v err=%v", res, err)
	}
}

type timedExecutor struct{ calls int }

func (*timedExecutor) Tools() []llm.Tool { return testTools }
func (e *timedExecutor) CallTool(ctx context.Context, _ string, _ json.RawMessage) (*llm.ToolResult, error) {
	e.calls++
	if e.calls == 1 {
		<-ctx.Done()
		// Even a misbehaving transport returning success after cancellation
		// must not supply evidence or attachments.
		return &llm.ToolResult{Content: "97", Images: [][]byte{{1}}}, nil
	}
	return &llm.ToolResult{Content: "42"}, nil
}

func TestToolTimeoutKeepsInvestigationAlive(t *testing.T) {
	limits := config.DefaultInvestigation()
	limits.ToolTimeout = 10 * time.Millisecond
	p := &mockProvider{responses: []*llm.ChatResponse{requestTool(), requestTool(), answer(rootDraft)}}
	ex := &timedExecutor{}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := New(p, ex, testLLMConfig(), testPrompts()).WithLimits(limits).Run(ctx, testPayload(), testScenario())
	if err != nil || ctx.Err() != nil || ex.calls != 2 || len(res.Images) != 0 || !strings.Contains(res.Summary, "=42") {
		t.Fatalf("result=%v err=%v", res, err)
	}
	msgs := p.requests[1].Messages
	if !strings.Contains(msgs[len(msgs)-1].Content, "timed out") {
		t.Fatal("missing timeout response")
	}
}

func TestToolDeadlineReservesFinalTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	limits := config.DefaultInvestigation()
	limits.ToolTimeout = 2 * time.Minute
	b := newBudget(ctx, limits)
	call, stop := b.toolContext(ctx)
	defer stop()
	outer, _ := ctx.Deadline()
	inner, _ := call.Deadline()
	if outer.Sub(inner) < 5*time.Second || outer.Sub(inner) > 7*time.Second {
		t.Fatalf("reserve %s", outer.Sub(inner))
	}
	b.toolDeadline = time.Now().Add(-time.Second)
	if !b.exhausted() || b.finalReason != "time" {
		t.Fatal("expired budget allowed calls")
	}
}
