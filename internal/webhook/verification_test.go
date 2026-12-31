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
	calls   int
	validAt int
	draft   string
}

func (p *verificationProvider) ChatCompletion(_ context.Context, _ *llm.ChatRequest) (*llm.ChatResponse, error) {
	p.calls++
	if p.calls == 1 {
		return &llm.ChatResponse{FinishReason: llm.FinishReasonToolCall, ToolCalls: []llm.ToolCall{{ID: "read", Name: "inventory__count", Arguments: "{}"}}}, nil
	}
	if p.draft != "" && p.calls-1 >= p.validAt {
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
	filename    string
}

func (r *recordingNotifier) SendMessage(ctx context.Context, _ string, msg string) error {
	r.messages = append(r.messages, msg)
	return ctx.Err()
}
func (r *recordingNotifier) SendDocument(_ context.Context, _ string, doc []byte, filename string, _ string) error {
	r.filename = filename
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
	if p.calls != 6 || len(n.messages) != 1 || strings.Contains(n.messages[0], "97") || !strings.Contains(n.messages[0], "HighCPU") || !json.Valid([]byte(n.document)) || n.attachments != 1 {
		t.Fatalf("calls %d, delivered %+v", p.calls, n)
	}

	j.scenario.Timeout.Duration = 0
	if err := h.investigate(j); err != nil {
		t.Fatal(err)
	}
	if p.calls != 6 || len(n.messages) != 2 || !strings.Contains(n.messages[1], "HighCPU") || n.attachments != 2 {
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
		{"s1#/unknown", 6, 1, "Original Grafana alert"},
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
		if tc.ref == "s1#/count" && (!strings.Contains(n.document, tc.message) || !strings.Contains(n.document, "inventory__count s1#/count")) {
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

func TestReportAttemptsAndRawWebhook(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		limit, validAt, wantAttempts int
		raw                          bool
	}{
		{"default fifth succeeds", 0, 5, 5, false},
		{"default exhausted", 0, 6, 5, true},
		{"first succeeds", 3, 1, 1, false},
		{"second succeeds", 3, 2, 2, false},
		{"custom exhausted", 3, 4, 3, true},
		{"no retries", 1, 2, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, q, p, tg := verificationHandler(t)
			if tc.limit != 0 {
				limits := config.DefaultInvestigation()
				limits.MaxReportAttempts = tc.limit
				h.agent = h.agent.WithLimits(limits)
			}
			slack := &recordingNotifier{}
			h.defaultChannels.Slack = "test-channel"
			h.notifiers["slack"] = slack
			p.validAt = tc.validAt
			p.draft = `{"findings":[{"id":"a","value_ref":"s1#/count"}]}`
			const body = `{"status":"firing","commonLabels":{"alertname":"HighCPU"},"alerts":[{"status":"firing","labels":{"host":"api"},"values":{"B":83.4},"custom":9007199254740993}],"message":"CPU > 80% on api (83.4)","extension":"kept"}`
			rec := httptest.NewRecorder()
			h.HandleWebhook(rec, httptest.NewRequest("POST", "/webhook", strings.NewReader(body)))
			if rec.Code != 202 || q.queued.payload == nil {
				t.Fatalf("unexpected response: %s", rec.Body.String())
			}
			if err := h.investigate(q.queued); err != nil {
				t.Fatal(err)
			}
			if p.calls != 1+tc.wantAttempts {
				t.Fatalf("model calls=%d, want 1 tool selection + %d drafts", p.calls, tc.wantAttempts)
			}
			for _, n := range []*recordingNotifier{tg, slack} {
				if len(n.messages) != 1 || n.attachments != 1 || strings.Contains(n.messages[0], "97") || strings.Contains(n.messages[0], "did not pass validation") {
					t.Fatalf("unexpected deliveries: %+v", n)
				}
				if tc.raw {
					var compact bytes.Buffer
					if json.Compact(&compact, []byte(n.document)) != nil || compact.String() != body || n.filename != "grafana-alert.json" || !strings.Contains(n.messages[0], "CPU > 80% on api (83.4)") {
						t.Fatalf("raw alert lost: %+v", n)
					}
				} else if !strings.HasSuffix(n.filename, ".md") || !strings.Contains(n.messages[0], "count=12") || strings.Contains(n.messages[0], "83.4") {
					t.Fatalf("expected a verified report: %+v", n)
				}
			}
		})
	}
}

func TestRawWebhookExcludesSuppressedAndResolved(t *testing.T) {
	h, q, _, n := verificationHandler(t)
	postAlerts(t, h, "g", alertJSON("firing", "old"))
	body := `{"status":"firing","groupKey":"g","commonLabels":{"alertname":"HighCPU"},"message":"old group text","title":"old group title","alerts":[` + alertJSON("firing", "old") + "," + alertJSON("resolved", "done") + `,{"status":"firing","fingerprint":"fresh","labels":{"host":"new"},"values":{"B":42},"vendor":"kept"}]}`
	h.HandleWebhook(httptest.NewRecorder(), httptest.NewRequest("POST", "/webhook", strings.NewReader(body)))
	if err := h.investigate(q.queued); err != nil {
		t.Fatal(err)
	}
	if len(n.messages) != 1 || !strings.Contains(n.messages[0], "host=new") || !strings.Contains(n.messages[0], "B=42") || !strings.Contains(n.document, "kept") || strings.Contains(n.document, "old") || strings.Contains(n.document, "done") || strings.Contains(n.messages[0], "old") {
		t.Fatalf("wrong alerts delivered: %+v", n)
	}
}
