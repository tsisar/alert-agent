package agent

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/tsisar/alert-agent/internal/llm"
)

func TestAmbiguousEvidence(t *testing.T) {
	for _, raw := range []string{`{"error":"denied","error":null,"data":95}`, `[{"value":1,"\u0076alue":95}]`, `{"status":"error","data":95`, `[{"value":95}`} {
		var e evidence
		if state := e.record(llm.ToolCall{}, &llm.ToolResult{Content: raw}); state != "invalid" || len(e.sources) != 0 {
			t.Errorf("accepted %q (%s)", raw, state)
		}
	}
	var e evidence
	for _, raw := range []string{services, "[WARN] response slow", `{"r":1,"R":2}`} {
		if state := e.record(llm.ToolCall{}, &llm.ToolResult{Content: raw}); state != "recorded" {
			t.Fatal(state)
		}
	}
	for _, key := range []string{"value_ref", "VALUE_REF"} {
		draft := strings.Replace(serviceDraft, `"value_ref"`, `"`+key+`":"s1#/1/cpu_percent","value_ref"`, 1)
		if _, err := e.validateReport(draft, 1, "alert"); !errors.Is(err, ErrInvalidReport) {
			t.Errorf("duplicate %s: %v", key, err)
		}
	}
	if _, ok := e.parseQuery(`{"source":"s2","Source":"s1"}`); ok {
		t.Error("ambiguous read")
	}
	if CallKey("read", json.RawMessage(`{"id":1,"id":2}`)) != "" {
		t.Error("ambiguous request")
	}
}

func TestEquivalentSampleCannotChallengeItself(t *testing.T) {
	var e evidence
	for _, raw := range []string{`{"timestamp":1700000000,"value":1}`, `{"timestamp":"2023-11-14T22:13:20Z","value":1.00}`} {
		e.record(llm.ToolCall{Name: "read"}, &llm.ToolResult{Content: raw})
	}
	_, err := e.validateReport(`{"findings":[{"id":"a","value_ref":"s1#/value"},{"id":"b","value_ref":"s2#/value"}],"hypotheses":[{"text":"Slow","finding_ids":["a"],"counter_ids":["b"]}]}`, 2, "alert")
	if !errors.Is(err, ErrEvidenceMismatch) {
		t.Fatal(err)
	}
}

func TestToolErrorPrivate(t *testing.T) {
	ex := &imageTestExecutor{run: func(int, string, json.RawMessage) (*llm.ToolResult, error) {
		return nil, errors.New("url?token=private")
	}}
	p := &mockProvider{responses: []*llm.ChatResponse{requestTool(), answer(rootDraft), answer(rootDraft)}}
	_, err := New(p, ex, testLLMConfig(), testPrompts()).Run(t.Context(), testPayload(), testScenario())
	if !errors.Is(err, ErrNoEvidence) || strings.Contains(p.requests[1].Messages[2].Content, "private") {
		t.Fatal("leaked tool error or recorded false evidence")
	}
}
