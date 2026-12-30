package agent

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/tsisar/alert-agent/internal/llm"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// WithTracing returns a copy. The underlying provider belongs to the server.
func (a Agent) WithTracing(tp trace.TracerProvider, captureContent bool) *Agent {
	a.tracer = tp.Tracer("github.com/tsisar/alert-agent/internal/agent")
	a.captureContent = captureContent
	return &a
}

const maxTraceContent = 32 << 10

func (a *Agent) startSpan(ctx context.Context, op, name string) (context.Context, trace.Span) {
	ctx, span := a.tracer.Start(ctx, op+" "+name)
	if span.IsRecording() {
		span.SetAttributes(
			attribute.String("gen_ai.operation.name", op),
			attribute.String("gen_ai.agent.name", "alert-agent"),
			attribute.String("gen_ai.conversation.id", span.SpanContext().TraceID().String()),
		)
	}
	return ctx, span
}

// Keep the accepted turn on the root. Ego reads the rendered answer here. Never export a rejected draft as the
// final answer or duplicate the conversation history on every model span.
func (a *Agent) message(span trace.Span, key, role, text string) {
	if !a.captureContent || !span.IsRecording() || text == "" {
		return
	}
	if len(text) > maxTraceContent {
		markOmitted(span)
		return
	}
	b, _ := json.Marshal([]any{map[string]any{"role": role, "parts": []any{map[string]string{"type": "text", "content": text}}}})
	setContent(span, key, string(b))
}

func markOmitted(span trace.Span) {
	span.SetAttributes(attribute.Bool("alert_agent.content_omitted", true), attribute.Bool("ego.input.truncated", true))
}

func setContent(span trace.Span, key, value string) {
	if len(value) > maxTraceContent {
		markOmitted(span)
		return
	}
	span.SetAttributes(attribute.String(key, value))
}

// Classifications are safe for aggregation. Error strings can contain
// credentials, prompts, rejected measurements or an entire HTTP response.
func outcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, ErrNoEvidence):
		return "no_evidence"
	case errors.Is(err, ErrNoToolCalls):
		return "no_tool_calls"
	case errors.Is(err, ErrEvidenceMismatch):
		return "evidence_mismatch"
	case errors.Is(err, ErrInvalidReport):
		return "invalid_report"
	case errors.Is(err, ErrRawJSONReport):
		return "raw_json"
	case errors.Is(err, ErrUnverifiedNumber):
		return "unverified_number"
	case errors.Is(err, ErrIncompleteReport):
		return "incomplete"
	default:
		return "error"
	}
}

func finishSpan(span trace.Span, err error) {
	status := outcome(err)
	span.SetAttributes(attribute.String("alert_agent.outcome", status))
	if err != nil {
		span.SetStatus(codes.Error, status)
	}
	span.End()
}

func (a *Agent) chat(ctx context.Context, stage string, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	model := req.Model
	if model == "" {
		model = a.llmCfg.Model
	}
	ctx, span := a.startSpan(ctx, "chat", model)
	span.SetAttributes(attribute.String("alert_agent.stage", stage),
		attribute.String("gen_ai.request.model", model),
		attribute.String("gen_ai.provider.name", a.llmCfg.Provider))
	if len(req.Messages) == 1 {
		// Ego derives the online sampling fingerprint from the first chat.
		a.message(span, "gen_ai.input.messages", "user", req.Messages[0].Content)
	}
	resp, err := a.provider.ChatCompletion(ctx, req)
	if err == nil && resp == nil {
		err = ErrIncompleteReport
	}
	if resp != nil {
		span.SetAttributes(attribute.StringSlice("gen_ai.response.finish_reasons", []string{string(resp.FinishReason)}))
		if resp.PromptTokens > 0 || resp.CompletionTokens > 0 {
			span.SetAttributes(attribute.Int("gen_ai.usage.input_tokens", resp.PromptTokens),
				attribute.Int("gen_ai.usage.output_tokens", resp.CompletionTokens))
		}
	}
	spanErr := err
	if spanErr == nil && resp.FinishReason != llm.FinishReasonStop && resp.FinishReason != llm.FinishReasonToolCall {
		spanErr = ErrIncompleteReport
	}
	finishSpan(span, spanErr)
	return resp, err
}

func (a *Agent) callTool(ctx context.Context, tools ToolExecutor, call llm.ToolCall, facts *evidence) (*llm.ToolResult, string, error) {
	ctx, span := a.startSpan(ctx, "execute_tool", call.Name)
	span.SetAttributes(attribute.String("gen_ai.tool.name", call.Name),
		attribute.String("gen_ai.tool.call.id", call.ID))
	result, err := tools.CallTool(ctx, call.Name, json.RawMessage(call.Arguments))
	// A transport can return a late result even after cancellation.
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil && result == nil {
		err = errors.New("missing tool response")
	}
	state := "error"
	if err == nil {
		state = facts.record(call, result)
	}
	span.SetAttributes(attribute.String("alert_agent.evidence", state))
	if a.captureContent && span.IsRecording() {
		setContent(span, "gen_ai.tool.call.arguments", call.Arguments)
		switch {
		case err != nil:
			setContent(span, "gen_ai.tool.call.result", `{"isError":true,"result":"tool failed"}`)
		case state == "recorded" && len(result.Content) <= maxTraceContent:
			// Keep arguments and tool output valid JSON even for text tools.
			data, _ := json.Marshal(map[string]any{"result": result.Content, "isError": false})
			setContent(span, "gen_ai.tool.call.result", string(data))
		case state == "limit" || state == "recorded":
			markOmitted(span)
		default:
			setContent(span, "gen_ai.tool.call.result", `{"result":"`+state+`"}`)
		}
	}
	finishSpan(span, err)
	return result, state, err
}
