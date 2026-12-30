package agent

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/extended-log-go/log"
)

const repeatWarning = "Repeated unchanged result. Do not repeat this request.\n"

// Preserve every tool call ID in the transcript, including local refusals.
// A report bundled with data requests must wait for a separate model turn.
func (a *Agent) runBatch(ctx context.Context, tools ToolExecutor, resp *llm.ChatResponse, facts *evidence, budget *runBudget, base int) ([]llm.Message, [][]byte, error) {
	calls := resp.ToolCalls
	messages := make([]llm.Message, 0, len(calls)+1)
	messages = append(messages, llm.Message{Role: llm.RoleAssistant, ToolCalls: calls, Thinking: resp.Thinking})
	var images [][]byte
	executed, blocked := 0, 0
	for _, tc := range calls {
		if err := ctx.Err(); err != nil {
			return nil, images, err
		}
		msg := llm.Message{Role: llm.RoleTool, ToolCallID: tc.ID}
		var key [sha256.Size]byte
		switch {
		case tc.Name == submitReport:
			msg.Content = "Report deferred. Read the tool results and submit_report alone."
		case budget.exhausted():
			msg.Content = "Call skipped: investigation budget exhausted. Finish using existing evidence."
		case executed >= maxToolCallsPerIteration:
			msg.Content = "Call skipped: tool budget for this step exhausted. No evidence recorded."
		default:
			key = requestKey(tc)
			if budget.history[key].unchanged >= budget.limits.MaxUnchangedCalls {
				msg.Content = "Call skipped: repeated request with unchanged results. Use earlier evidence or change the query."
				budget.repeated++
				blocked++
			}
		}
		if msg.Content != "" {
			budget.skipped++
			messages = append(messages, msg)
			continue
		}

		executed++
		budget.calls++
		if !a.quiet {
			log.Infof("tool call: name=%s id=%s", tc.Name, tc.ID)
		}
		window := &budget.window
		limit := budget.limits.MaxToolResultBytes
		index := base + len(messages)
		if tc.Name == readEvidence {
			msg.Content = window.read(facts, index, tc.Arguments, limit-len(repeatWarning))
			if budget.observe(key, "recorded", &llm.ToolResult{Content: msg.Content}) {
				msg.Content = repeatWarning + msg.Content
			}
			messages = append(messages, msg)
			continue
		}
		if reason := facts.scope.refusal(tc); reason != "" {
			budget.scopeRejected++
			if !a.quiet {
				log.Warnf("[agent] blocked out-of-scope or invalid PromQL before dispatch: tool=%s id=%s", tc.Name, tc.ID)
			}
			msg.Content = "Request blocked before dispatch. No evidence recorded. " + reason
			if len(msg.Content) > limit-len(repeatWarning) {
				msg.Content = "Request blocked before dispatch. Check the alert matchers. No evidence recorded."
			}
			if budget.observe(key, "scope_mismatch", nil) {
				msg.Content = repeatWarning + msg.Content
			}
			messages = append(messages, msg)
			continue
		}
		callCtx, cancel := budget.toolContext(ctx)
		result, state, err := a.callTool(callCtx, tools, tc, facts)
		cancel()
		if ctx.Err() != nil {
			return nil, images, ctx.Err()
		}
		repeated := budget.observe(key, state, result)
		if repeated {
			limit -= len(repeatWarning)
		}
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			budget.timeouts++
			msg.Content = "error: tool timed out. No evidence recorded. Narrow the query or try another source."
		case err != nil:
			msg.Content = "error: tool request failed. Check the tool schema or try another source. No evidence recorded."
		case state == "scope_mismatch":
			budget.scopeRejected++
			if !a.quiet {
				log.Warnf("[agent] rejected response with conflicting labels: tool=%s id=%s", tc.Name, tc.ID)
			}
			msg.Content = "The result conflicts with the alert labels. No evidence recorded. Check the metric and selector."
		case state == "recorded":
			msg.Content = window.recorded(facts, index, limit)
		case state == "image":
			msg.Content = result.Content
			images = append(images, result.Images...)
		default:
			msg.Content = "No usable evidence (" + state + "). Narrow the query or try another source."
		}
		if len(msg.Content) > limit {
			// Never publish a fragment of an error or image response as evidence.
			notice := "Oversized " + state + " response omitted. No citable measurements."
			window.removed += len(msg.Content) - len(notice)
			msg.Content = notice
		}
		if repeated {
			// Keep the body following the evidence header byte-for-byte intact.
			msg.Content = repeatWarning + msg.Content
		}
		messages = append(messages, msg)
	}
	if executed == 0 && blocked > 0 {
		budget.finalReason = "repeated"
	}
	return messages, images, nil
}
