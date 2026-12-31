package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tsisar/alert-agent/internal/agent"
	"github.com/tsisar/alert-agent/internal/config"
	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/alert-agent/internal/notify"
	"github.com/tsisar/alert-agent/internal/scenario"
	"github.com/tsisar/alert-agent/internal/storage"
)

type verificationQueue struct{ queued job }

func (q *verificationQueue) Enqueue(j job)          { q.queued = j }
func (*verificationQueue) Shutdown(context.Context) {}

type verificationProvider struct {
	calls int
	draft string
}

func (p *verificationProvider) ChatCompletion(_ context.Context, _ *llm.ChatRequest) (*llm.ChatResponse, error) {
	p.calls++
	if p.calls == 1 {
		return &llm.ChatResponse{FinishReason: llm.FinishReasonToolCall, ToolCalls: []llm.ToolCall{{ID: "read", Name: "inventory__count", Arguments: "{}"}}}, nil
	}
	if p.draft != "" {
		return &llm.ChatResponse{FinishReason: llm.FinishReasonToolCall, ToolCalls: []llm.ToolCall{{ID: "finish", Name: "submit_report", Arguments: p.draft}}}, nil
	}
	return &llm.ChatResponse{FinishReason: llm.FinishReasonStop, Content: "There are 97 missing records."}, nil
}

type inventory struct{}

func (inventory) Tools() []llm.Tool { return []llm.Tool{{Name: "inventory__count"}} }
func (inventory) CallTool(context.Context, string, json.RawMessage) (*llm.ToolResult, error) {
	return &llm.ToolResult{Content: `{"count":12}`}, nil
}

type recordingNotifier struct {
	messages    []string
	attachments int
	document    string
}

func (r *recordingNotifier) SendMessage(ctx context.Context, _ string, msg string) error {
	r.messages = append(r.messages, msg)
	return ctx.Err()
}
func (r *recordingNotifier) SendDocument(_ context.Context, _ string, doc []byte, _ string, _ string) error {
	r.document = string(doc)
	r.attachments++
	return nil
}
func (r *recordingNotifier) SendPhoto(context.Context, string, []byte, string) error {
	r.attachments++
	return nil
}

func verificationHandler(t *testing.T) (*Handler, *verificationQueue, *verificationProvider, *recordingNotifier) {
	t.Helper()
	db, err := storage.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.Seed(db); err != nil {
		t.Fatal(err)
	}
	p := &verificationProvider{}
	a := agent.New(p, inventory{}, config.LLMConfig{}, storage.NewPromptRepository(db))
	n := &recordingNotifier{}
	h := NewHandler(testScenarios(), a, map[string]notify.Notifier{"telegram": n}, scenario.Channels{}, NewDeduplicator(time.Hour))
	q := &verificationQueue{}
	h.SetQueue(q)
	return h, q, p, n
}

func TestWebhookWithheldReport(t *testing.T) {
	h, q, p, n := verificationHandler(t)
	postAlerts(t, h, "g", alertJSON("firing", "a"))
	j := q.queued
	if j.payload == nil {
		t.Fatal("job missing")
	}
	if err := h.investigate(j); err != nil {
		t.Fatal(err)
	}
	if p.calls != 3 || len(n.messages) != 1 || strings.Contains(n.messages[0], "97") || !strings.Contains(n.messages[0], "unverified") || n.attachments != 0 {
		t.Fatalf("calls %d, delivered %+v", p.calls, n)
	}

	j.scenario.Timeout.Duration = 0
	if err := h.investigate(j); err != nil {
		t.Fatal(err)
	}
	if p.calls != 3 || len(n.messages) != 2 || !strings.Contains(n.messages[1], "timed out") {
		t.Fatalf("timeout delivered %+v", n)
	}
}

func TestWebhookPausedReasonTakesPriority(t *testing.T) {
	h, q, _, _ := verificationHandler(t)
	data := []byte(`{"status":"resolved","state":"ok","commonLabels":{"alertname":"Disk"},"alerts":[{"status":"resolved","labels":{"alertname":"Disk"},"annotations":{"grafana_state_reason":"Paused"}}]}`)
	rec := httptest.NewRecorder()
	h.HandleWebhook(rec, httptest.NewRequest("POST", "/webhook", bytes.NewReader(data)))
	if !strings.Contains(rec.Body.String(), `"status":"paused"`) || q.queued.prompt != h.agent.PausedPrompt() {
		t.Fatalf("wrong status %s", rec.Body.String())
	}
}

func TestWebhookReportReferences(t *testing.T) {
	for _, tc := range []struct {
		ref                string
		calls, attachments int
		message            string
	}{
		{"s1#/count", 2, 1, "count=12"},
		{"s1#/unknown", 3, 0, "unverified"},
	} {
		h, q, p, n := verificationHandler(t)
		p.draft = `{"findings":[{"id":"a","value_ref":"` + tc.ref + `"}]}`
		postAlerts(t, h, "g", alertJSON("firing", "a"))
		if err := h.investigate(q.queued); err != nil {
			t.Fatal(err)
		}
		if p.calls != tc.calls || len(n.messages) != 1 || !strings.Contains(n.messages[0], tc.message) || n.attachments != tc.attachments {
			t.Fatalf("calls %d delivered %+v", p.calls, n)
		}
		if tc.attachments > 0 && (!strings.Contains(n.document, tc.message) || !strings.Contains(n.document, "inventory__count s1#/count")) {
			t.Fatalf("missing observation in %q", n.document)
		}
	}
}

func TestLocalCooldownOwnership(t *testing.T) {
	h, q, _, _ := verificationHandler(t)
	postAlerts(t, h, "g", alertJSON("firing", "a"), alertJSON("firing", "b"))
	old := q.queued
	postAlerts(t, h, "g", alertJSON("resolved", "a"))
	postAlerts(t, h, "g", alertJSON("firing", "a"))
	if err := h.investigate(old); err != nil {
		t.Fatal(err)
	}
	d := h.dedup.(*Deduplicator)
	if left := time.Until(d.seen[dedupKey("g|a")].until); left < 59*time.Minute {
		t.Fatalf("new reservation shortened: %s", left)
	}
	if left := time.Until(d.seen[dedupKey("g|b")].until); left > 5*time.Minute || left < 4*time.Minute {
		t.Fatalf("failed cooldown: %s", left)
	}
}
