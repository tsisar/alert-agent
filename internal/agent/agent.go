package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/tsisar/alert-agent/internal/config"
	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/alert-agent/internal/model"
	"github.com/tsisar/alert-agent/internal/scenario"
	"github.com/tsisar/alert-agent/internal/storage"
	"github.com/tsisar/extended-log-go/log"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const (
	maxIterations            = 20
	maxToolCallsPerIteration = 10
	maxSummaryLen            = 280
)

// Errors returned by Run when the model's final answer cannot be trusted
// after the bounded collection and report corrections.
var (
	// ErrNoToolCalls means the scenario has tools, but the model wrote its
	// report without calling any of them, so every number in it is unverified.
	ErrNoToolCalls = errors.New("model answered without calling any tools")
	// ErrRawJSONReport means the model returned a bare JSON document instead
	// of a human-readable report.
	ErrRawJSONReport = errors.New("model returned raw JSON instead of a report")
)

// templatePlaceholder matches unfilled template slots of two or more words,
// such as "<alert name>" or "<service_name>". Single words are left alone so
// that markup like "<b>" or "<br>" is not mistaken for a placeholder.
var templatePlaceholder = regexp.MustCompile(`<[A-Za-z]+(?:[ _-][A-Za-z]+)+>`)

// Result holds the output of an agent investigation.
type Result struct {
	display             *presentation
	MeasurementFallback bool // Original alert must accompany these measurements.
	Summary             string
	Report              string
	Images              [][]byte
	Findings            []string
	Diagnosis           Diagnosis
	Freshness           Freshness
}

// TimeoutWithImages retains completed captures for the timeout notice.
// No draft or unverified measurements are returned to the caller.
type TimeoutWithImages struct {
	Images [][]byte
}

func (*TimeoutWithImages) Error() string { return context.DeadlineExceeded.Error() }
func (*TimeoutWithImages) Unwrap() error { return context.DeadlineExceeded }

// Recorder decorates the provider and filtered tools for a single investigation.
// Its finish callback runs even if validation fails.
type Recorder interface {
	Start(payload *model.WebhookPayload, sc *scenario.Scenario, system, modelName string, briefing bool, provider llm.Provider, tools ToolExecutor) (llm.Provider, ToolExecutor, func())
}

func (a Agent) WithRecorder(rec Recorder) *Agent {
	a.recorder = rec
	return &a
}

// Quiet suppresses investigation logs when evaluating private recordings.
func (a Agent) Quiet() *Agent { a.quiet = true; return &a }

// Agent orchestrates an LLM tool-use loop to investigate a Grafana alert.
type Agent struct {
	briefing       bool
	now            func() time.Time
	recorder       Recorder
	quiet          bool
	limits         config.InvestigationConfig
	tracer         trace.Tracer
	captureContent bool
	provider       llm.Provider
	executor       ToolExecutor
	llmCfg         config.LLMConfig
	prompts        storage.PromptRepository
}

func New(provider llm.Provider, executor ToolExecutor, llmCfg config.LLMConfig, prompts storage.PromptRepository) *Agent {
	return &Agent{
		now:      time.Now,
		limits:   config.DefaultInvestigation(),
		tracer:   noop.NewTracerProvider().Tracer("alert-agent"),
		provider: provider,
		executor: executor,
		llmCfg:   llmCfg,
		prompts:  prompts,
	}
}

// WithReferenceTime pins measurement checks during replay. Wall-clock
// deadlines and tool timeouts remain live.
func (a Agent) WithReferenceTime(t time.Time) *Agent {
	a.now = func() time.Time { return t }
	return &a
}

// Run performs the investigation: builds a prompt from the alert and scenario,
// enters the tool-use loop, and returns the final report.
func (a Agent) Run(ctx context.Context, payload *model.WebhookPayload, sc *scenario.Scenario) (result *Result, err error) {
	ctx, span := a.startSpan(ctx, "invoke_agent", "alert-agent")
	span.SetAttributes(attribute.String("alert_agent.scenario", sc.Name), attribute.String("alert_agent.stage", "investigation"))
	budget := newBudget(ctx, a.limits)
	facts := evidence{
		scope:  alertScope(payload, sc.Prompt),
		now:    a.now,
		window: sampleWindow{asOf: a.now().UTC(), started: latestStart(payload), maxAge: a.limits.MaxSampleAge},
	}
	var collectionRetry, reportRetry bool
	reportAttempts := 0
	defer func() {
		budget.trace(span)
		corrected := collectionRetry || reportRetry
		span.SetAttributes(
			attribute.Int("alert_agent.observations", len(facts.sources)),
			attribute.Int("alert_agent.report_attempts", reportAttempts),
			attribute.Bool("alert_agent.correction_success", corrected && result != nil && !result.MeasurementFallback && len(facts.sources) > 0),
			attribute.Int("alert_agent.numeric_matches", facts.count),
			attribute.Bool("alert_agent.collection_retry", collectionRetry),
			attribute.Bool("alert_agent.report_retry", reportRetry),
			attribute.Bool("alert_agent.correction_requested", corrected))
		if result != nil {
			a.message(span, "gen_ai.output.messages", "assistant", result.Report)
			span.SetAttributes(attribute.Bool("alert_agent.images_only", len(facts.sources) == 0 && len(result.Images) > 0))
		}
		finishSpan(span, err)
	}()
	prompts, err := a.prompts.GetAll()
	if err != nil {
		return nil, fmt.Errorf("load prompts: %w", err)
	}

	var filter ToolExecutor = NewFilteredExecutor(a.executor, sc.Tools)
	if a.recorder != nil {
		var finish func()
		a.provider, filter, finish = a.recorder.Start(payload, sc, prompts.System, a.llmCfg.Model, a.briefing, a.provider, filter)
		defer finish()
	}
	tools := newImageExecutor(filter, sc.SendImages)
	tools.quiet = a.quiet
	toolDefs := tools.Tools()
	if len(toolDefs) == 0 {
		return nil, fmt.Errorf("%w: no MCP tools available for scenario %q", ErrNoEvidence, sc.Name)
	}
	if !a.quiet {
		log.Debugf("[agent] scenario=%q tools=%d timeout=%s priority=%s",
			sc.Name, len(toolDefs), sc.Timeout.Duration, sc.Priority)

		toolNames := make([]string, len(toolDefs))
		for i, t := range toolDefs {
			toolNames[i] = t.Name
		}
		log.Debugf("[agent] available tools: %v", toolNames)
	}
	userContent, err := buildUserMessage(payload, sc)
	if err != nil {
		return nil, fmt.Errorf("build user message: %w", err)
	}

	userContent += facts.scope.instructions()
	userContent += "\nFor exact example calls, use only the specified arguments. The application renders Markdown. Finish with submit_report using the exact evidence pointers, even when the scenario includes a report template."
	a.message(span, "gen_ai.input.messages", "user", userContent)
	if !a.quiet {
		log.Debugf("[agent] user message length: %d chars", len(userContent))
		log.Tracef("[agent] user message:\n%s", userContent)
	}

	messages := []llm.Message{
		{Role: llm.RoleUser, Content: userContent},
	}

	var images [][]byte
	defer func() {
		if sc.SendImages && len(images) > 0 && errors.Is(err, context.DeadlineExceeded) {
			err = &TimeoutWithImages{Images: images}
		}
	}()
	systemPrompt := prompts.System + evidenceInstructions + planningInstructions + budget.instructions() + facts.window.instructions()
	withReport := append(toolDefs[:len(toolDefs):len(toolDefs)], reportTool())

	// Collection and report validation have separate limits. Once collection
	// stops, only a rejected draft can trigger another tool-free request.
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		final := budget.exhausted()
		if !final && i == maxIterations {
			budget.finalReason = "steps"
			final = true
		}
		if len(facts.sources) > 0 {
			toolDefs = withReport
		}
		if final {
			if len(facts.sources) == 0 && len(images) == 0 {
				return nil, ErrNoEvidence
			}
			toolDefs = nil
			messages = append(messages, llm.Message{Role: llm.RoleUser, Content: `Finish now. Return only {"findings":[{"id":"a","value_ref":"<exact evidence pointer>"}],"summary_ids":["a"]}. Replace the placeholder with a real pointer to a recent measurement already seen. No Markdown or report text.`})
		}
		if !a.quiet {
			log.Debugf("[agent] iteration %d: sending %d messages to LLM", i+1, len(messages))
		}

		req := &llm.ChatRequest{
			SystemPrompt: systemPrompt,
			RequireTool:  budget.calls == budget.scopeRejected && !final,
			Messages:     messages,
			Tools:        toolDefs,
			MaxTokens:    a.llmCfg.MaxTokens,
		}
		if err := budget.window.prepare(req, a.llmCfg.ContextLimit); err != nil {
			return nil, err
		}
		messages = req.Messages
		resp, err := a.chat(ctx, "investigation", req)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, fmt.Errorf("chat completion (iteration %d): %w", i, err)
		}

		budget.account(req, resp)
		if a.llmCfg.ContextLimit > 0 && resp.PromptTokens > 0 {
			budget.window.overhead = max(0, resp.PromptTokens-estimateTokens(req))
		}
		if resp.FinishReason == llm.FinishReasonLength {
			budget.truncated++
			if final || budget.truncated > 1 {
				return nil, fmt.Errorf("%w: output length limit", ErrIncompleteReport)
			}
			// A cut-off assistant message can include partial or even apparently
			// complete tool calls. Discard all of it and request a fresh turn.
			messages = append(messages, llm.Message{Role: llm.RoleUser, Content: "Your response was truncated and discarded. No calls in it ran. Retry from scratch with fewer calls or a smaller complete report. Do not continue a JSON fragment."})
			continue
		}

		if !a.quiet {
			log.Debugf("[agent] LLM response: finish_reason=%s tool_calls=%d content_length=%d prompt_tokens=%d",
				resp.FinishReason, len(resp.ToolCalls), len(resp.Content), resp.PromptTokens)

			if resp.Content != "" {
				log.Tracef("[agent] LLM content: %s", truncate(resp.Content, 500))
			}
		}
		draft := resp.Content
		submitted := resp.FinishReason == llm.FinishReasonToolCall && len(resp.ToolCalls) == 1 && resp.ToolCalls[0].Name == submitReport
		if submitted {
			draft = resp.ToolCalls[0].Arguments
		}
		if submitted || (resp.FinishReason == llm.FinishReasonStop && len(resp.ToolCalls) == 0) {
			if len(facts.sources) == 0 && len(images) > 0 {
				// Preserve screenshot-only workflows without publishing model guesses.
				text := alertName(payload) + " — captured images only. No independent measurements available."
				return &Result{Summary: text, Report: text, Images: images}, nil
			}
			name := alertName(payload)
			if len(facts.sources) > 0 {
				reportAttempts++
			}
			accepted, reportErr := facts.validateReport(draft, budget.calls, name)
			if reportErr != nil {
				span.SetAttributes(attribute.String("alert_agent.rejection_reason", outcome(reportErr)))
				span.AddEvent("alert_agent.report_rejected", trace.WithAttributes(attribute.String("reason", outcome(reportErr)), attribute.Int("iteration", i+1)))
				// Keep the pre-evidence correction separate. Only submitted
				// drafts consume report attempts, not tool calls or review turns.
				retry := reportAttempts < a.limits.MaxReportAttempts
				if len(facts.sources) == 0 {
					retry = !collectionRetry
				}
				if retry {
					if len(facts.sources) == 0 {
						collectionRetry = true
					} else {
						reportRetry = true
					}
					if !a.quiet {
						log.Warnf("[agent] rejecting answer: report_attempt=%d limit=%d err=%v", reportAttempts, a.limits.MaxReportAttempts, reportErr)
					}
					// Do not feed a rejected draft and its invented values back to the model.
					messages = append(messages, llm.Message{Role: llm.RoleUser, Content: correctionMessage(reportErr)})
					continue
				}

				// Never salvage claims from a rejected draft. A single scoped
				// measurement series can independently support an observation.
				accepted = facts.seriesReport(payload, budget.calls, name)
				if accepted == nil {
					return nil, fmt.Errorf("final answer (iteration %d): %w", i+1, reportErr)
				}
				accepted.MeasurementFallback = true
				span.SetAttributes(attribute.Bool("alert_agent.measurement_fallback", true))
				if !a.quiet {
					log.Warnf("[agent] rejected final draft (%s), reporting verified measurements only", outcome(reportErr))
				}
			}
			accepted.Images = images
			plan := reviewPlan{budget: budget, facts: &facts, tools: tools, prior: req, draft: draft, name: name}
			initial := accepted
			if !accepted.MeasurementFallback {
				accepted = a.review(ctx, plan, accepted)
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// An optional check can run long enough for the first report to age out.
			if accepted == initial && budget.reviewReason != "" && initial.Freshness.Recent > 0 {
				accepted, err = facts.validateReport(draft, budget.calls, name)
				if err != nil {
					return nil, err
				}
				accepted.Images = initial.Images
			}
			if a.briefing {
				status := a.present(ctx, budget, payload, accepted)
				span.SetAttributes(attribute.String("alert_agent.briefing", status))
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if !a.quiet {
				log.Infof("agent finished: iterations=%d tool_calls=%d observations=%d review=%s report_length=%d", budget.turns, budget.calls, len(facts.sources), budget.reviewOutcome, len(accepted.Report))
			}
			span.SetAttributes(attribute.String("alert_agent.summary", "rendered"), attribute.Int("alert_agent.findings", len(accepted.Findings)),
				attribute.String("alert_agent.diagnosis", accepted.Diagnosis.Status),
				attribute.Int("alert_agent.hypotheses", accepted.Diagnosis.Hypotheses),
				attribute.Int("alert_agent.conflicts", accepted.Diagnosis.Conflicts),
				attribute.Int("alert_agent.missing_evidence", accepted.Diagnosis.Missing),
				attribute.Int("alert_agent.recent_samples", accepted.Freshness.Recent),
				attribute.Int("alert_agent.undated_samples", accepted.Freshness.Undated),
				attribute.Int("alert_agent.historical_samples", accepted.Freshness.Historical),
				attribute.Int("alert_agent.before_alert_samples", accepted.Freshness.BeforeAlert),
				attribute.Int("alert_agent.future_samples", accepted.Freshness.Future),
				attribute.Int("alert_agent.invalid_timestamps", accepted.Freshness.Invalid))
			return accepted, nil
		}
		if final || resp.FinishReason != llm.FinishReasonToolCall || len(resp.ToolCalls) == 0 {
			return nil, fmt.Errorf("%w: finish reason %q", ErrIncompleteReport, resp.FinishReason)
		}

		batch, captures, err := a.runBatch(ctx, tools, resp, &facts, budget, len(messages))
		images = append(images, captures...)
		if err != nil {
			return nil, err
		}
		messages = append(messages, batch...)
	}

}

func checkText(content string) error {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ErrIncompleteReport
	}
	if strings.HasPrefix(trimmed, "```") {
		trimmed = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trimmed, "```"), "```"))
		if strings.HasPrefix(strings.ToLower(trimmed), "json") {
			trimmed = strings.TrimSpace(trimmed[4:])
		}
	}
	if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && json.Valid([]byte(trimmed)) {
		return ErrRawJSONReport
	}
	return nil
}

// correctionMessage tells the model why its final answer was rejected.
func correctionMessage(reason error) string {
	switch {
	case errors.Is(reason, ErrNoEvidence):
		return "No usable data was returned. Call a permitted tool that can supply evidence. Do not infer values from errors or empty results."
	case errors.Is(reason, ErrUnverifiedNumber):
		return "Invalid calculation. Use only IDs of earlier numeric observations, valid precision and a nonzero divisor."
	case errors.Is(reason, ErrEvidenceMismatch), errors.Is(reason, ErrInvalidReport):
		return "Rejected: " + reason.Error() + ". Retry submit_report using direct findings only. Copy the exact sN# pointer LEFT of = into value_ref, never its value. For subject_ref use a distinct label in the same row or omit it. Omit hypotheses, root_cause_id and calculations. Select recent findings for summary_ids."
	case errors.Is(reason, ErrNoToolCalls):
		return "Your answer was rejected: you did not call any tools, so its values are not verified. " +
			"Do not rely on the alert payload alone and do not invent values, timestamps or tool results. " +
			"Call the available tools now to check the current values, then write the report."
	}
	return "Submit a complete structured report."
}

func alertName(payload *model.WebhookPayload) string {
	if name := payload.CommonLabels["alertname"]; name != "" {
		return name
	}
	if len(payload.Alerts) == 1 && payload.Alerts[0].Labels["alertname"] != "" {
		return payload.Alerts[0].Labels["alertname"]
	}
	return "Grafana alert"
}

func buildUserMessage(payload *model.WebhookPayload, sc *scenario.Scenario) (string, error) {
	alertJSON, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal alert payload: %w", err)
	}

	msg := fmt.Sprintf("## Alert\n\n```json\n%s\n```\n\n## Scenario: %s\n\n%s\n\nTime budget: %s. Priority: %s.",
		string(alertJSON),
		sc.Name,
		sc.Prompt,
		sc.Timeout.String(),
		sc.Priority,
	)

	return msg, nil
}

// ResolvedPrompt returns the resolved alert notification prompt.
func (a *Agent) ResolvedPrompt() string {
	s, _ := a.prompts.Get("resolved")
	return s
}

// PausedPrompt returns the paused alert notification prompt.
func (a *Agent) PausedPrompt() string {
	s, _ := a.prompts.Get("paused")
	return s
}

// Notify makes a single LLM call to produce a short notification message
// for non-firing alerts (resolved, paused). No investigation is performed.
func (a *Agent) Notify(ctx context.Context, payload *model.WebhookPayload, prompt string) (message string, err error) {
	ctx, span := a.startSpan(ctx, "invoke_agent", "alert-agent")
	span.SetAttributes(attribute.String("alert_agent.stage", "status"))
	defer func() {
		a.message(span, "gen_ai.output.messages", "assistant", message)
		finishSpan(span, err)
	}()
	if payload.Status == "resolved" && !payload.Paused() && strings.EqualFold(payload.StateReason(), "NoData") {
		return "RESOLVED " + alertName(payload) + " — no data. Recovery is unconfirmed.", nil
	}
	alertJSON, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal alert payload: %w", err)
	}

	a.message(span, "gen_ai.input.messages", "user", prompt+string(alertJSON))
	resp, err := a.chat(ctx, "status", &llm.ChatRequest{
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: prompt + string(alertJSON)},
		},
		MaxTokens: a.llmCfg.SummaryMaxToks,
	})
	if err != nil {
		return "", fmt.Errorf("notify LLM call: %w", err)
	}

	status := "RESOLVED"
	if payload.Paused() {
		status = "PAUSED"
	}
	msg := strings.TrimSpace(resp.Content)
	if resp.FinishReason != llm.FinishReasonStop || len(resp.ToolCalls) > 0 || checkText(msg) != nil ||
		!strings.HasPrefix(msg, status+" ") || templatePlaceholder.MatchString(msg) {
		return status + " " + alertName(payload), nil
	}
	// Labels may contain numbers (e.g. host names), measurements and
	// timestamps from a resolved alert are stale.
	var labels evidence
	for _, label := range payload.CommonLabels {
		labels.addNumbers(origin{}, label)
	}
	for _, alert := range payload.Alerts {
		for _, label := range alert.Labels {
			labels.addNumbers(origin{}, label)
		}
	}
	if labels.checkNumbers(msg) != nil {
		return status + " " + alertName(payload), nil
	}
	return msg, nil
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
