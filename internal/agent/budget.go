package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/tsisar/alert-agent/internal/config"
	"github.com/tsisar/alert-agent/internal/llm"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// WithLimits returns an agent copy with deployment-wide defaults. Usage,
// deadlines and repeated results are always scoped to one investigation.
func (a Agent) WithLimits(limits config.InvestigationConfig) *Agent {
	a.limits = limits
	return &a
}

type callHistory struct {
	digest    [sha256.Size]byte
	unchanged int
}

// A token cap is soft: the provider reports usage after each model request.
// Allow bounded report attempts without further tools when a cap is hit.
type runBudget struct {
	scopeRejected                 int
	briefingAttempts              int
	window                        contextWindow
	limits                        config.InvestigationConfig
	toolDeadline                  time.Time
	calls, skipped, tokens, turns int
	repeated, timeouts, truncated int
	estimated                     bool
	history                       map[[sha256.Size]byte]callHistory
	finalReason                   string
	reviewReason, reviewOutcome   string
}

func newBudget(ctx context.Context, limits config.InvestigationConfig) *runBudget {
	b := &runBudget{
		limits:  limits,
		window:  contextWindow{views: make(map[int]*evidenceView)},
		history: make(map[[sha256.Size]byte]callHistory),
	}
	if deadline, ok := ctx.Deadline(); ok {
		// Leave the model up to ten seconds to finish after a slow MCP call.
		reserve := min(time.Until(deadline)/10, 10*time.Second)
		b.toolDeadline = deadline.Add(-reserve)
	}
	return b
}

func (b *runBudget) trace(span trace.Span) {
	span.SetAttributes(
		attribute.Int("alert_agent.tool_calls", b.calls),
		attribute.Int("alert_agent.briefing_attempts", b.briefingAttempts),
		attribute.Int("alert_agent.scope_rejections", b.scopeRejected),
		attribute.Int("alert_agent.tool_previews", b.window.previews),
		attribute.Int("alert_agent.evidence_reads", b.window.reads),
		attribute.Int("alert_agent.context_compactions", b.window.compactions),
		attribute.Int("alert_agent.tool_bytes_removed", b.window.removed),
		attribute.Int("alert_agent.skipped_calls", b.skipped),
		attribute.Int("alert_agent.repeated_calls_blocked", b.repeated),
		attribute.Int("alert_agent.tool_timeouts", b.timeouts),
		attribute.Int("alert_agent.tokens", b.tokens),
		attribute.Bool("alert_agent.estimated_usage", b.estimated),
		attribute.Int("alert_agent.truncated_responses", b.truncated),
	)
	if b.reviewReason != "" {
		span.SetAttributes(attribute.String("alert_agent.review_reason", b.reviewReason), attribute.String("alert_agent.review_outcome", b.reviewOutcome))
	}
	if b.finalReason != "" {
		span.SetAttributes(attribute.String("alert_agent.finalization_reason", b.finalReason))
	}
}

func (b *runBudget) account(req *llm.ChatRequest, resp *llm.ChatResponse) {
	b.turns++
	input, output := resp.PromptTokens, resp.CompletionTokens
	// OpenAI-compatible endpoints can omit usage. Estimate each missing
	// component independently, including replayed history and tool schemas.
	if input <= 0 {
		input = estimateTokens(req)
		b.estimated = true
	}
	if output <= 0 {
		output = estimateTokens(resp)
		b.estimated = true
	}
	b.tokens += input + output
}

func estimateTokens(value any) int {
	data, _ := json.Marshal(value)
	return max(1, (len(data)+2)/3)
}

func (b *runBudget) exhausted() bool {
	if b.finalReason != "" {
		return true
	}
	switch {
	case b.tokens >= b.limits.MaxTokens:
		b.finalReason = "tokens"
	case b.calls >= b.limits.MaxToolCalls:
		b.finalReason = "tools"
	case !b.toolDeadline.IsZero() && !time.Now().Before(b.toolDeadline):
		b.finalReason = "time"
	}
	return b.finalReason != ""
}

func (b *runBudget) toolContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(b.limits.ToolTimeout)
	if !b.toolDeadline.IsZero() && b.toolDeadline.Before(deadline) {
		deadline = b.toolDeadline
	}
	return context.WithDeadline(ctx, deadline)
}

// Hash canonical arguments rather than retaining potentially large payloads.
// Count equal outputs only. A changing query result makes progress.
func requestKey(tc llm.ToolCall) [sha256.Size]byte {
	key := CallKey(tc.Name, json.RawMessage(tc.Arguments))
	if key == "" {
		key = tc.Name + ":" + tc.Arguments
	}
	return sha256.Sum256([]byte(key))
}

func (b *runBudget) observe(key [sha256.Size]byte, state string, result *llm.ToolResult) bool {
	// Images use the separate panel cache.
	if state == "image" {
		delete(b.history, key)
		return false
	}
	var digest [sha256.Size]byte
	if state == "recorded" {
		digest = sha256.Sum256([]byte(result.Content))
	} else {
		// Repeated errors or empty results remain unusable even when their
		// diagnostic messages change.
		digest = sha256.Sum256([]byte("unusable:" + state))
	}
	previous := b.history[key]
	if previous.digest != digest {
		previous = callHistory{digest: digest}
	}
	previous.unchanged++
	b.history[key] = previous
	return previous.unchanged >= b.limits.MaxUnchangedCalls
}

func (b *runBudget) instructions() string {
	return fmt.Sprintf("\nInvestigation limits: %d cumulative input and output tokens and %d tool calls. After %d unchanged results from the same request, use the evidence already returned or change the query.", b.limits.MaxTokens, b.limits.MaxToolCalls, b.limits.MaxUnchangedCalls)
}
