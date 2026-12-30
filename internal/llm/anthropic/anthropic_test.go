package anthropic

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/tsisar/alert-agent/internal/llm"
)

func TestCacheLastMessage(t *testing.T) {
	msgs := []anthropic.MessageParam{
		anthropic.NewUserMessage(anthropic.NewTextBlock("first turn")),
		anthropic.NewUserMessage(
			anthropic.NewToolResultBlock("call_1", "result a", false),
			anthropic.NewToolResultBlock("call_2", "result b", false),
		),
	}

	cacheLastMessage(msgs)

	last, _ := json.Marshal(msgs[len(msgs)-1])
	if !strings.Contains(string(last), "cache_control") {
		t.Errorf("expected cache_control on the last message, got %s", last)
	}

	first, _ := json.Marshal(msgs[0])
	if strings.Contains(string(first), "cache_control") {
		t.Errorf("earlier messages should not carry a cache breakpoint, got %s", first)
	}
}

func TestConvertMessages_ThinkingBlocksComeFirst(t *testing.T) {
	messages := []llm.Message{
		{Role: llm.RoleUser, Content: "investigate"},
		{
			Role: llm.RoleAssistant,
			Thinking: []llm.ThinkingBlock{
				{Text: "let me check the dashboard", Signature: "sig-abc"},
			},
			ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "query", Arguments: `{}`}},
		},
	}

	out, err := convertMessages(messages)
	if err != nil {
		t.Fatalf("convertMessages: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(out))
	}

	assistant := out[1]
	if len(assistant.Content) != 2 {
		t.Fatalf("assistant blocks = %d, want 2 (thinking + tool_use)", len(assistant.Content))
	}

	// The thinking block must be first, with its signature preserved.
	thinking := assistant.Content[0].OfThinking
	if thinking == nil {
		t.Fatal("first assistant block is not a thinking block")
	}
	if thinking.Thinking != "let me check the dashboard" || thinking.Signature != "sig-abc" {
		t.Errorf("thinking block not preserved: %+v", thinking)
	}

	if assistant.Content[1].OfToolUse == nil {
		t.Error("second assistant block is not a tool_use block")
	}
}

func TestConvertMessages_CoalescesToolResults(t *testing.T) {
	messages := []llm.Message{
		{Role: llm.RoleUser, Content: "investigate"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "call_1", Name: "query", Arguments: `{"q":"up"}`},
			{ID: "call_2", Name: "panel", Arguments: `{}`},
		}},
		{Role: llm.RoleTool, ToolCallID: "call_1", Content: "result one"},
		{Role: llm.RoleTool, ToolCallID: "call_2", Content: ""},
		{Role: llm.RoleAssistant, Content: "done"},
	}

	out, err := convertMessages(messages)
	if err != nil {
		t.Fatalf("convertMessages: %v", err)
	}

	// user, assistant(tool_use), user(2 tool_results), assistant(text)
	if len(out) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(out))
	}

	if out[0].Role != anthropic.MessageParamRoleUser {
		t.Errorf("msg[0] role = %s, want user", out[0].Role)
	}

	if out[1].Role != anthropic.MessageParamRoleAssistant {
		t.Errorf("msg[1] role = %s, want assistant", out[1].Role)
	}
	if len(out[1].Content) != 2 {
		t.Errorf("assistant tool_use blocks = %d, want 2", len(out[1].Content))
	}

	// The two consecutive tool results must collapse into one user message.
	if out[2].Role != anthropic.MessageParamRoleUser {
		t.Errorf("msg[2] role = %s, want user", out[2].Role)
	}
	if len(out[2].Content) != 2 {
		t.Fatalf("coalesced tool_result blocks = %d, want 2", len(out[2].Content))
	}

	// Empty tool output is replaced with a placeholder so the API accepts it.
	second := out[2].Content[1].OfToolResult
	if second == nil {
		t.Fatal("second block is not a tool_result")
	}
	if len(second.Content) == 0 || second.Content[0].OfText == nil || second.Content[0].OfText.Text == "" {
		t.Error("empty tool result content was not replaced with a placeholder")
	}

	if out[3].Role != anthropic.MessageParamRoleAssistant {
		t.Errorf("msg[3] role = %s, want assistant", out[3].Role)
	}
}

func TestStreamInvestigation(t *testing.T) {
	for _, effort := range []string{"", "medium"} {
		t.Run("effort="+effort, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Choice struct {
						Type string `json:"type"`
					} `json:"tool_choice"`
					Thinking struct {
						Type string `json:"type"`
					} `json:"thinking"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				if (effort == "" && request.Choice.Type != "any") || (effort != "" && (request.Choice.Type != "" || request.Thinking.Type != "adaptive")) {
					t.Errorf("unexpected choice: %+v", request)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, event := range []struct{ name, data string }{
					{"message_start", `{"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","model":"test","content":[],"usage":{"input_tokens":4,"cache_creation_input_tokens":2,"cache_read_input_tokens":3,"output_tokens":1}}}`},
					{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":7}}`},
					{"message_stop", `{"type":"message_stop"}`},
				} {
					_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
				}
			}))
			defer srv.Close()
			provider := New("local", srv.URL, "test", effort).Quiet()
			out, err := provider.ChatCompletion(t.Context(), &llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "alert"}}, Tools: []llm.Tool{{Name: "read"}}, RequireTool: true})
			if err != nil || out.PromptTokens != 9 || out.CompletionTokens != 7 || out.FinishReason != llm.FinishReasonLength {
				t.Fatalf("out=%+v err=%v", out, err)
			}
		})
	}
}
