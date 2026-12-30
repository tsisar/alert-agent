package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/tsisar/alert-agent/internal/config"
	"github.com/tsisar/alert-agent/internal/llm"
)

const (
	initialReport = `{"findings":[{"id":"a","value_ref":"s1#/value"}],"hypotheses":[{"text":"Slow consumer","finding_ids":["a"]}],"missing":["Throughput"]}`
	checkedReport = `{"findings":[{"id":"x","value_ref":"s1#/value"},{"id":"y","value_ref":"s2#/rate"}],"hypotheses":[{"text":"Slow consumer","finding_ids":["x"],"counter_ids":["y"]}]}`
)

type reviewExecutor struct{ *imageTestExecutor }

func (reviewExecutor) Tools() []llm.Tool {
	return []llm.Tool{{Name: "query_prometheus", ReadOnly: true}, {Name: "write"}, {Name: "panel__get_panel_image", ReadOnly: true}, {Name: "excluded", ReadOnly: true}}
}

func reviewScenarioProvider(turns ...*llm.ChatResponse) (*mockProvider, reviewExecutor) {
	p := &mockProvider{responses: append([]*llm.ChatResponse{requestTool(), submit(initialReport)}, turns...)}
	ex := reviewExecutor{&imageTestExecutor{run: func(i int, _ string, _ json.RawMessage) (*llm.ToolResult, error) {
		if i == 1 {
			return &llm.ToolResult{Content: `{"value":17}`}, nil
		}
		return &llm.ToolResult{Content: `{"rate":34}`}, nil
	}}}
	return p, ex
}

func nextQuery() *llm.ChatResponse {
	resp := requestTool()
	resp.ToolCalls[0].Arguments = `{"example":98}`
	resp.ToolCalls[0].ID = "next"
	return resp
}

func TestReviewChecksCounterevidenceOnce(t *testing.T) {
	p, ex := reviewScenarioProvider(nextQuery(), answer(checkedReport))
	sc := testScenario()
	sc.Tools = []string{"query_prometheus", "write", "panel__get_panel_image"}
	result, err := New(p, ex, testLLMConfig(), testPrompts()).Run(t.Context(), testPayload(), sc)
	if err != nil || result.Diagnosis.Status != "conflicting" || p.calls != 4 || ex.calls != 2 || !strings.Contains(result.Report, "challenged by [2]") {
		t.Fatalf("%+v %v %d/%d", result, err, p.calls, ex.calls)
	}
	plan, final := p.requests[2], p.requests[3]
	if len(plan.Tools) != 1 || plan.Tools[0].Name != "query_prometheus" || !strings.Contains(plan.Messages[len(plan.Messages)-1].Content, "missing evidence") || len(final.Tools) != 0 {
		t.Fatal("review tools, task or finalization incorrect")
	}
	msgs := final.Messages
	if m := msgs[len(msgs)-2]; m.ToolCallID != "next" || !strings.HasPrefix(m.Content, "Evidence s2") {
		t.Fatalf("missing review evidence %+v", m)
	}
}

func TestReviewFallback(t *testing.T) {
	invalid := nextQuery()
	invalid.ToolCalls[0].Name = "write"
	batch := nextQuery()
	batch.ToolCalls = append(batch.ToolCalls, requestTool().ToolCalls[0])
	cut := nextQuery()
	cut.FinishReason = llm.FinishReasonLength
	repeat := requestTool()
	repeat.ToolCalls[0].Arguments = `{ "example": 97 }`
	for _, tc := range []struct {
		name  string
		turns []*llm.ChatResponse
		want  int
	}{
		{"finished", []*llm.ChatResponse{answer("DONE")}, 1},
		{"provider error", nil, 1},
		{"unlisted", []*llm.ChatResponse{invalid}, 1},
		{"repeat", []*llm.ChatResponse{repeat}, 1},
		{"multiple", []*llm.ChatResponse{batch}, 1},
		{"truncated", []*llm.ChatResponse{cut}, 1},
		{"invented", []*llm.ChatResponse{nextQuery(), answer("wrong 101")}, 2},
		{"only original evidence", []*llm.ChatResponse{nextQuery(), answer(`{"findings":[{"id":"x","value_ref":"s1#/value"}]}`)}, 2},
		{"only new evidence", []*llm.ChatResponse{nextQuery(), answer(`{"findings":[{"id":"x","value_ref":"s2#/rate"}]}`)}, 2},
		{"more tools", []*llm.ChatResponse{nextQuery(), nextQuery()}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, ex := reviewScenarioProvider(tc.turns...)
			res, err := New(p, ex, testLLMConfig(), testPrompts()).Run(t.Context(), testPayload(), testScenario())
			if err != nil || res.Diagnosis.Status != "insufficient" || res.Summary != "HighCPU — value=17 (time unknown)" || ex.calls != tc.want || len(p.requests) != tc.want+2 {
				t.Fatalf("res=%+v err=%v calls=%d/%d", res, err, p.calls, ex.calls)
			}
		})
	}
}

func TestReviewRespectsBudgets(t *testing.T) {
	for _, tc := range []string{"disabled", "tools", "tokens", "new usage", "failed check", "cancelled"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p, ex := reviewScenarioProvider(nextQuery())
			limits := config.DefaultInvestigation()
			wantTurns, wantTools := 2, 1
			switch tc {
			case "disabled":
				limits.ReviewEnabled = false
			case "tools":
				limits.MaxToolCalls = 1
			case "tokens":
				for _, turn := range p.responses {
					turn.PromptTokens = 10
					turn.CompletionTokens = 10
				}
				limits.MaxTokens = 100
			case "new usage":
				p.responses[2].PromptTokens = limits.MaxTokens
				wantTurns = 3
			case "failed check", "cancelled":
				wantTurns, wantTools = 3, 2
				run := ex.run
				ex.run = func(i int, name string, args json.RawMessage) (*llm.ToolResult, error) {
					if i == 1 {
						return run(i, name, args)
					}
					if tc == "cancelled" {
						cancel()
					}
					return nil, context.DeadlineExceeded
				}
			}
			res, err := New(p, ex, testLLMConfig(), testPrompts()).WithLimits(limits).Run(ctx, testPayload(), testScenario())
			if tc == "cancelled" {
				if !errors.Is(err, context.Canceled) || res != nil {
					t.Fatalf("res=%+v err=%v", res, err)
				}
			} else if err != nil || res.Diagnosis.Status != "insufficient" {
				t.Fatalf("%+v %v", res, err)
			}
			if p.calls != wantTurns || ex.calls != wantTools {
				t.Fatalf("model=%d tools=%d", p.calls, ex.calls)
			}
		})
	}
}

func TestReviewReadsHiddenEvidenceLocally(t *testing.T) {
	body := `{"a":17,"b":[` + strings.Repeat("1,", 9000) + `2],"z":23}`
	draft := strings.Replace(initialReport, "/value", "/a", 1)
	revised := `{"findings":[{"id":"x","value_ref":"s1#/a"},{"id":"y","value_ref":"s1#/z"}]}`
	for _, filter := range []string{"/a", "/z"} {
		p := &mockProvider{responses: []*llm.ChatResponse{requestTool(), answer(draft), readTurn(`{"source":"s1","contains":"` + filter + `"}`), answer(revised)}}
		ex := fixedResult(body)
		got, err := New(p, ex, testLLMConfig(), testPrompts()).Run(t.Context(), testPayload(), testScenario())
		if err != nil || ex.calls != 1 || len(p.requests[2].Tools) != 1 || p.requests[2].Tools[0].Name != readEvidence {
			t.Fatalf("res=%+v err=%v", got, err)
		}
		if filter == "/a" && (p.calls != 3 || got.Diagnosis.Status != "insufficient") {
			t.Fatal("used an already visible page")
		}
		if filter == "/z" && (p.calls != 4 || !strings.Contains(got.Report, "z=23")) {
			t.Fatal("lost new local evidence")
		}
	}
}

func TestReviewCannotClearKnownConflict(t *testing.T) {
	p, ex := reviewScenarioProvider(nextQuery(), answer(`{"findings":[{"id":"a","value_ref":"s1#/value"},{"id":"b","value_ref":"s1#/other"},{"id":"c","value_ref":"s2#/rate"}]}`))
	p.responses[1] = submit(`{"findings":[{"id":"a","value_ref":"s1#/value"},{"id":"b","value_ref":"s1#/other"}],"hypotheses":[{"text":"Slow consumer","finding_ids":["a"],"counter_ids":["b"]}]}`)
	run := ex.run
	ex.run = func(i int, name string, args json.RawMessage) (*llm.ToolResult, error) {
		if i == 1 {
			return &llm.ToolResult{Content: `{"value":17,"other":24}`}, nil
		}
		return run(i, name, args)
	}
	got, err := New(p, ex, testLLMConfig(), testPrompts()).Run(t.Context(), testPayload(), testScenario())
	if err != nil || got.Diagnosis.Status != "conflicting" || p.calls != 4 {
		t.Fatalf("res=%+v err=%v", got, err)
	}
}

func TestReviewGoalsAndStepLimit(t *testing.T) {
	for _, tc := range []struct {
		d    Diagnosis
		want string
	}{
		{Diagnosis{Status: "hypothesis"}, "alternative"},
		{Diagnosis{Status: "observations_only"}, ""},
		{Diagnosis{Status: "source_reported"}, ""},
		{Diagnosis{Missing: 1, Conflicts: 1}, "conflict"},
	} {
		if got, _ := reviewGoal(tc.d); got != tc.want {
			t.Errorf("goal=%q want %q", got, tc.want)
		}
	}
	budget := newBudget(t.Context(), config.DefaultInvestigation())
	budget.turns = maxIterations
	initial := &Result{Diagnosis: Diagnosis{Missing: 1}}
	got := new(Agent).review(t.Context(), reviewPlan{budget: budget}, initial)
	if got != initial || budget.reviewOutcome != "budget" {
		t.Fatal("review started without room for finalization")
	}
}
