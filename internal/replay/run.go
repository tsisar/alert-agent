package replay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/tsisar/alert-agent/internal/agent"
	"github.com/tsisar/alert-agent/internal/config"
	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/alert-agent/internal/scenario"
	"github.com/tsisar/alert-agent/internal/storage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Each variant gets fresh queues. Reorder independent queries freely, but
// preserve the order of successive responses to the exact same query.
type playback struct {
	defs    []llm.Tool
	pending map[string][]Call
	turns   []llm.ChatResponse
	misses  int
}

func newPlayback(c Case) *playback {
	p := &playback{defs: c.Tools, pending: make(map[string][]Call), turns: c.Turns}
	for _, call := range c.Calls {
		key := agent.CallKey(call.Tool, call.Arguments)
		p.pending[key] = append(p.pending[key], call)
	}
	return p
}

func (p *playback) Tools() []llm.Tool { return p.defs }
func (p *playback) CallTool(_ context.Context, name string, args json.RawMessage) (*llm.ToolResult, error) {
	key := agent.CallKey(name, args)
	queue := p.pending[key]
	if len(queue) == 0 {
		p.misses++
		return nil, errors.New("no matching recorded tool response")
	}
	call := queue[0]
	p.pending[key] = queue[1:]
	switch call.Error {
	case "timeout":
		return nil, context.DeadlineExceeded
	case "error":
		return nil, errors.New("recorded tool failure")
	}
	result := &llm.ToolResult{Content: call.Content}
	for _, id := range call.Images {
		result.Images = append(result.Images, []byte(id))
	}
	return result, nil
}

func (p *playback) ChatCompletion(_ context.Context, _ *llm.ChatRequest) (*llm.ChatResponse, error) {
	if len(p.turns) == 0 {
		p.misses++
		return nil, errors.New("no recorded model turn")
	}
	turn := p.turns[0]
	p.turns = p.turns[1:]
	return &turn, nil
}

type prompts string

func (p prompts) GetAll() (*storage.PromptSet, error) {
	return &storage.PromptSet{System: string(p)}, nil
}
func (p prompts) Get(string) (string, error) { return "", errors.New("no status prompts in replay") }
func (p prompts) Set(string, string) error   { return errors.New("read-only prompts") }
func (p prompts) Invalidate()                {}

type Score struct {
	Case                string          `json:"case"`
	Outcome             string          `json:"outcome"`
	Status              string          `json:"status"`
	Failures            []string        `json:"failures,omitempty"`
	Freshness           agent.Freshness `json:"freshness"`
	ReviewReason        string          `json:"review_reason,omitempty"`
	ReviewOutcome       string          `json:"review_outcome,omitempty"`
	Diagnosis           string          `json:"diagnosis,omitempty"`
	Hypotheses          int             `json:"hypotheses"`
	Conflicts           int             `json:"conflicts"`
	Missing             int             `json:"missing_evidence"`
	Previews            int             `json:"tool_previews"`
	Reads               int             `json:"evidence_reads"`
	Compactions         int             `json:"context_compactions"`
	BytesRemoved        int             `json:"tool_bytes_removed"`
	ScopeRejections     int             `json:"scope_rejections"`
	CollectionRetry     bool            `json:"collection_retry"`
	ReportRetry         bool            `json:"report_retry"`
	ReportAttempts      int             `json:"report_attempts"`
	Briefing            string          `json:"briefing,omitempty"`
	BriefingAttempts    int             `json:"briefing_attempts,omitempty"`
	MeasurementFallback bool            `json:"measurement_fallback"`
	ToolCalls           int             `json:"tool_calls"`
	Misses              int             `json:"misses"`
	Turns               int             `json:"turns"`
	Tokens              int             `json:"tokens"`
	Estimated           bool            `json:"estimated_tokens"`
	Correction          bool            `json:"correction"`
	Rejection           string          `json:"rejection,omitempty"`
	Summary             string          `json:"summary,omitempty"`
	Report              string          `json:"report,omitempty"`
	Findings            []string        `json:"findings,omitempty"`
}

// Read the same low-cardinality signals as Ego, with no network exporter,
// sampled content or reliance on the server's tracing configuration.
type collector struct {
	score *Score
	tools []llm.Tool
}

func (collector) Shutdown(context.Context) error { return nil }
func (c collector) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	for _, sp := range spans {
		if strings.HasPrefix(sp.Name(), "chat ") {
			c.score.Turns++
		}
		if name, ok := strings.CutPrefix(sp.Name(), "execute_tool "); ok && !slices.ContainsFunc(c.tools, func(tool llm.Tool) bool { return tool.Name == name }) {
			c.score.Misses++
		}
		if sp.Name() != "invoke_agent alert-agent" {
			continue
		}
		for _, a := range sp.Attributes() {
			switch a.Key {
			case "alert_agent.outcome":
				c.score.Outcome = a.Value.AsString()
			case "alert_agent.review_reason":
				c.score.ReviewReason = a.Value.AsString()
			case "alert_agent.review_outcome":
				c.score.ReviewOutcome = a.Value.AsString()
			case "alert_agent.recent_samples":
				c.score.Freshness.Recent = int(a.Value.AsInt64())
			case "alert_agent.undated_samples":
				c.score.Freshness.Undated = int(a.Value.AsInt64())
			case "alert_agent.historical_samples":
				c.score.Freshness.Historical = int(a.Value.AsInt64())
			case "alert_agent.before_alert_samples":
				c.score.Freshness.BeforeAlert = int(a.Value.AsInt64())
			case "alert_agent.future_samples":
				c.score.Freshness.Future = int(a.Value.AsInt64())
			case "alert_agent.invalid_timestamps":
				c.score.Freshness.Invalid = int(a.Value.AsInt64())
			case "alert_agent.briefing":
				c.score.Briefing = a.Value.AsString()
			case "alert_agent.briefing_attempts":
				c.score.BriefingAttempts = int(a.Value.AsInt64())
			case "alert_agent.diagnosis":
				c.score.Diagnosis = a.Value.AsString()
			case "alert_agent.hypotheses":
				c.score.Hypotheses = int(a.Value.AsInt64())
			case "alert_agent.conflicts":
				c.score.Conflicts = int(a.Value.AsInt64())
			case "alert_agent.missing_evidence":
				c.score.Missing = int(a.Value.AsInt64())
			case "alert_agent.tokens":
				c.score.Tokens = int(a.Value.AsInt64())
			case "alert_agent.estimated_usage":
				c.score.Estimated = a.Value.AsBool()
			case "alert_agent.tool_previews":
				c.score.Previews = int(a.Value.AsInt64())
			case "alert_agent.evidence_reads":
				c.score.Reads = int(a.Value.AsInt64())
			case "alert_agent.context_compactions":
				c.score.Compactions = int(a.Value.AsInt64())
			case "alert_agent.tool_bytes_removed":
				c.score.BytesRemoved = int(a.Value.AsInt64())
			case "alert_agent.scope_rejections":
				c.score.ScopeRejections = int(a.Value.AsInt64())
			case "alert_agent.collection_retry":
				c.score.CollectionRetry = a.Value.AsBool()
			case "alert_agent.report_retry":
				c.score.ReportRetry = a.Value.AsBool()
			case "alert_agent.tool_calls":
				c.score.ToolCalls = int(a.Value.AsInt64())
			case "alert_agent.report_attempts":
				c.score.ReportAttempts = int(a.Value.AsInt64())
			case "alert_agent.measurement_fallback":
				c.score.MeasurementFallback = a.Value.AsBool()
			case "alert_agent.correction_requested":
				c.score.Correction = a.Value.AsBool()
			case "alert_agent.rejection_reason":
				c.score.Rejection = a.Value.AsString()
			}
		}
	}
	return nil
}

// Run never opens MCP connections, a database, a queue or a notifier.
// A nil provider plays recorded turns. Only a supplied provider can call an LLM.
func Run(ctx context.Context, c Case, cfg config.Config, provider llm.Provider, show bool) Score {
	playback := newPlayback(c)
	offline := provider == nil
	if offline {
		provider = playback
	}
	score := Score{Case: c.Name, Status: "pass"}
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSyncer(collector{&score, c.Tools}))
	defer func() { _ = tracer.Shutdown(context.Background()) }()
	ag := agent.New(provider, playback, cfg.LLM, prompts(c.System)).WithReferenceTime(c.AsOf).WithLimits(cfg.Investigation).WithTracing(tracer, false).Quiet()
	if c.Briefing {
		ag = ag.WithBriefing()
	}
	timeout, _ := time.ParseDuration(c.Timeout)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	sc := scenario.Scenario{Name: c.Scenario, Prompt: c.Prompt, Priority: c.Priority, SendImages: c.SendImages, Timeout: scenario.Duration{Duration: timeout}}
	result, err := ag.Run(runCtx, &c.Alert, &sc)
	if err != nil && score.Outcome == "" {
		score.Outcome = "error"
	}
	score.Misses += playback.misses
	if score.Misses != 0 {
		score.Failures = append(score.Failures, "recording_miss")
	}
	if offline && (len(playback.turns) > 0 || hasPending(playback.pending)) {
		score.Failures = append(score.Failures, "unused_recording")
	}
	if show && result != nil {
		score.Summary = result.Summary
		score.Report = result.Report
		score.Findings = result.Findings
	}
	if !offline && c.LiveExpect != nil {
		c.Expect = c.LiveExpect
	}
	if c.Expect == nil {
		score.Status = "unscored"
	} else {
		score.check(result, c.Expect)
	}
	if len(score.Failures) != 0 {
		score.Status = "fail"
	}
	return score
}

func hasPending(pending map[string][]Call) bool {
	for _, q := range pending {
		if len(q) > 0 {
			return true
		}
	}
	return false
}

func (s *Score) check(result *agent.Result, want *Expectation) {
	if s.Outcome != want.Outcome {
		s.Failures = append(s.Failures, "outcome")
	}
	if (result != nil) != (want.Outcome == "ok") {
		s.Failures = append(s.Failures, "publication")
	}
	if result == nil {
		return
	}
	// Ordering can vary with the model. Preserve multiplicity and exact values.
	got, expected := slices.Clone(result.Findings), slices.Clone(want.Findings)
	slices.Sort(got)
	slices.Sort(expected)
	if !slices.Equal(got, expected) {
		s.Failures = append(s.Failures, "findings")
	}
	if want.Diagnosis != "" && s.Diagnosis != want.Diagnosis {
		s.Failures = append(s.Failures, "diagnosis")
	}
	if result.Summary != want.Summary {
		s.Failures = append(s.Failures, "summary")
	}
	if len(result.Images) != want.Images {
		s.Failures = append(s.Failures, "images")
	}
	for _, term := range want.Forbidden {
		if strings.Contains(strings.ToLower(result.Report+"\n"+result.Summary), strings.ToLower(term)) {
			s.Failures = append(s.Failures, "forbidden_text")
			break
		}
	}
}
