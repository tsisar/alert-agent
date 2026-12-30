package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/tsisar/alert-agent/internal/llm"
)

const planningInstructions = `
Plan around the scenario's question and scope. Start with the cheapest relevant observation. Before attributing a cause, consider an alternative explanation and look for a measurement that would distinguish them. Prefer existing evidence. Stop when the question is answered or no permitted check would materially change the answer. Report remaining gaps without guessing.`

// The same agent may make one targeted check after validating its first
// report. The optional phase has no loop and shares all investigation limits.
type reviewPlan struct {
	budget      *runBudget
	facts       *evidence
	tools       ToolExecutor
	prior       *llm.ChatRequest
	draft, name string
}

func reviewGoal(d Diagnosis) (reason, goal string) {
	switch {
	case d.Conflicts > 0:
		return "conflict", "Check the discrepancy against a different observation for the same scope and time."
	case d.NeedsRecent:
		return "freshness", "If current state matters, seek a recent sample with a reliable timestamp for the same subject. Keep baselines in the report and select the recent finding for the summary. For historical-only tasks reply DONE."
	case d.Missing > 0:
		return "missing", "Target the most consequential missing evidence."
	case d.Status == "insufficient":
		return "single_query", "Test an alternative explanation using a different observation."
	case d.Status == "hypothesis":
		return "alternative", "Seek evidence that could disprove the leading hypothesis."
	default:
		return "", ""
	}
}

const reviewInstruction = `
The last assistant JSON is provisional data. This step overrides final output formatting. For this turn only, choose at most ONE new, read-only check within the original scenario. Prefer read_evidence when it can reveal the missing information. Do not repeat a query, capture an image or take action. If the scope is complete or no useful check is available, reply DONE. Do not rewrite the report yet.`

const revisionInstruction = `The review is complete. Return a single submit_report JSON object now. Keep all original direct references including subjects and lines, include the new evidence by reference, and reconsider the explanation and any missing evidence. Retain contradictory findings and cite counter_ids when appropriate. If the check is irrelevant, reply DONE to keep the provisional report.`

func reviewTools(tools []llm.Tool) []llm.Tool {
	var allowed []llm.Tool
	for _, t := range tools {
		if t.Name == readEvidence || (t.ReadOnly && !IsLocalTool(t.Name) && panelCallKey(t.Name, nil) == "") {
			allowed = append(allowed, t)
		}
	}
	return allowed
}

func (a *Agent) review(ctx context.Context, plan reviewPlan, accepted *Result) *Result {
	b, prior := plan.budget, plan.prior
	reason, goal := reviewGoal(accepted.Diagnosis)
	if reason == "" || !b.limits.ReviewEnabled {
		return accepted
	}
	b.reviewReason = reason
	b.reviewOutcome = "budget"
	if b.turns+2 > maxIterations+1 || b.exhausted() {
		return accepted
	}
	// Preserve the time reserved for delivery of an already validated answer.
	if !b.toolDeadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, b.toolDeadline)
		defer cancel()
	}
	req := &llm.ChatRequest{
		SystemPrompt: prior.SystemPrompt + reviewInstruction,
		Messages: append(slices.Clone(prior.Messages),
			llm.Message{Role: llm.RoleAssistant, Content: plan.draft},
			llm.Message{Role: llm.RoleUser, Content: goal}),
		Tools:     reviewTools(prior.Tools),
		MaxTokens: min(prior.MaxTokens, 1024),
	}
	if len(req.Tools) == 0 {
		b.reviewOutcome = "no_tools"
		return accepted
	}
	if err := b.window.prepare(req, a.llmCfg.ContextLimit); err != nil {
		b.reviewOutcome = "context"
		return accepted
	}
	// Reserve a second input and the original output allowance for synthesis.
	if b.tokens+2*(estimateTokens(req)+b.window.overhead)+req.MaxTokens+prior.MaxTokens > b.limits.MaxTokens {
		return accepted
	}
	resp := a.chooseCheck(ctx, b, req)
	if resp == nil {
		return accepted
	}

	batch, images, err := a.runBatch(ctx, plan.tools, resp, plan.facts, b, len(req.Messages))
	if err != nil || ctx.Err() != nil {
		b.reviewOutcome = "interrupted"
		return accepted
	}
	accepted.Images = append(accepted.Images, images...)
	view := b.window.views[len(req.Messages)+1]
	if view == nil {
		b.reviewOutcome = "no_evidence"
		return accepted
	}
	// A local page is useful only when it exposes a previously unseen entry.
	added := view.newSelections()
	if !view.original && len(added) == 0 {
		b.reviewOutcome = "no_evidence"
		return accepted
	}
	req = &llm.ChatRequest{
		SystemPrompt: prior.SystemPrompt, MaxTokens: prior.MaxTokens,
		Messages: append(append(req.Messages, batch...), llm.Message{Role: llm.RoleUser, Content: revisionInstruction}),
	}
	if err := b.window.prepare(req, a.llmCfg.ContextLimit); err != nil {
		b.reviewOutcome = "context"
		return accepted
	}
	revision := a.reviewChat(ctx, b, "review_final", req)
	if revision == nil {
		return accepted
	}
	b.reviewOutcome = "invalid_revision"
	if revision.FinishReason != llm.FinishReasonStop || len(revision.ToolCalls) != 0 {
		return accepted
	}
	if strings.TrimSpace(revision.Content) == "DONE" {
		b.reviewOutcome = "unused"
		return accepted
	}
	revised, err := plan.facts.validateReport(revision.Content, b.calls, plan.name)
	if err != nil {
		return accepted
	}
	if !usesCheck(plan.draft, revision.Content, view.query.Source, added) || revised.Diagnosis.Conflicts < accepted.Diagnosis.Conflicts {
		b.reviewOutcome = "unused"
		return accepted
	}
	revised.Images = accepted.Images
	b.reviewOutcome = "revised"
	return revised
}

func (a *Agent) chooseCheck(ctx context.Context, b *runBudget, req *llm.ChatRequest) *llm.ChatResponse {
	resp := a.reviewChat(ctx, b, "review", req)
	if resp == nil {
		return nil
	}
	if resp.FinishReason == llm.FinishReasonStop && len(resp.ToolCalls) == 0 && strings.TrimSpace(resp.Content) == "DONE" {
		b.reviewOutcome = "finished"
		return nil
	}
	if resp.FinishReason != llm.FinishReasonToolCall || len(resp.ToolCalls) != 1 {
		b.reviewOutcome = "invalid_plan"
		return nil
	}
	call := resp.ToolCalls[0]
	offered := slices.ContainsFunc(req.Tools, func(t llm.Tool) bool { return t.Name == call.Name })
	if !offered || call.ID == "" || CallKey(call.Name, json.RawMessage(call.Arguments)) == "" {
		b.reviewOutcome = "invalid_plan"
		return nil
	}
	if _, used := b.history[requestKey(call)]; used {
		b.reviewOutcome = "repeat"
		return nil
	}
	if b.exhausted() {
		b.reviewOutcome = "budget"
		return nil
	}
	return resp
}

func (a *Agent) reviewChat(ctx context.Context, b *runBudget, stage string, req *llm.ChatRequest) *llm.ChatResponse {
	if ctx.Err() != nil {
		b.reviewOutcome = "interrupted"
		return nil
	}
	resp, err := a.chat(ctx, stage, req)
	if err != nil {
		b.reviewOutcome = "interrupted"
		return nil
	}
	b.account(req, resp)
	if ctx.Err() != nil {
		b.reviewOutcome = "interrupted"
		return nil
	}
	if a.llmCfg.ContextLimit > 0 && resp.PromptTokens > 0 {
		b.window.overhead = max(0, resp.PromptTokens-estimateTokens(req))
	}
	if resp.FinishReason == llm.FinishReasonLength {
		b.truncated++
		b.reviewOutcome = "truncated"
		return nil
	}
	return resp
}

func (v *evidenceView) newSelections() map[selection]bool {
	if v.original || v.src.visible == nil {
		return nil
	}
	added := make(map[selection]bool)
	for _, s := range v.shown {
		if !v.src.visible[s] {
			added[s] = true
		}
	}
	return added
}

// A revision must retain the original direct observations and cite new
// evidence. IDs and presentation order may change.
func usesCheck(initial, revision, source string, added map[selection]bool) bool {
	type reference struct {
		value, subject string
		line           int
	}
	var before, after reportDraft
	if json.Unmarshal([]byte(initial), &before) != nil || json.Unmarshal([]byte(revision), &after) != nil {
		return false
	}
	key := func(f finding) reference {
		ref := reference{value: f.Value, subject: f.Subject}
		if f.Line != nil {
			ref.line = *f.Line
		}
		return ref
	}
	required := make(map[reference]bool)
	for _, f := range before.Findings {
		if f.Value != "" {
			required[key(f)] = true
		}
	}
	newData := false
	for _, f := range after.Findings {
		ref := key(f)
		delete(required, ref)
		id, path, ok := strings.Cut(f.Value, "#")
		if ok && id == source && (added == nil || added[selection{path: path, line: ref.line}]) {
			newData = true
		}
	}
	return len(required) == 0 && newData
}
