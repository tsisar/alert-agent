# Quality tracing with OpenTelemetry and Ego

The agent can send OTLP/HTTP protobuf traces to [Ego](https://github.com/triageagent-dev/ego#instrumenting-your-own-agent)
or an OpenTelemetry Collector. One investigation attempt is one trace and one
conversation. Every scenario uses the same agent name, `alert-agent`. Status
notifications are separate turns. The trace starts in the worker and ends at
the agent result. Queue delay and notifier delivery are outside this interval.

## Enable metadata first

Set the following environment variables on the agent and restart it. This
example assumes an OTLP/HTTP receiver on the same host. For a remote receiver
use its HTTPS endpoint or a local collector with a protected upstream link.

```sh
export ALERT_AGENT_TRACING_ENABLED=true
export ALERT_AGENT_TRACE_CONTENT=false
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
```

Ego requires a bearer token. Supply `OTEL_EXPORTER_OTLP_HEADERS` from a secret
with the value `Authorization=Bearer%20<URL-encoded-token>`. The token belongs to
the receiver, separate from LLM and MCP credentials. The exporter appends
`/v1/traces` to the base URL. For a full URL including the path, use
`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` instead. This exporter uses HTTP, typically
port 4318. A gRPC-only endpoint requires a collector or a different exporter.

The two switches are also available as `tracing.enabled` and
`tracing.capture_content` in YAML. Both default to false. Enabling tracing
requires a valid endpoint. Exports are batched in the background. A failing
receiver can cause dropped traces. Shutdown allows five seconds for flushing.

Optional `OTEL_RESOURCE_ATTRIBUTES` can identify the deployment, tenant or eval
set, for example `deployment.environment.name=staging,ego.tenant=ops`. Leave
session and conversation IDs unset in resource attributes so individual
investigations stay separate.

## Content for scoring

With metadata alone, Ego can show timings, tool activity, errors and usage.
Scoring the actual answer requires `ALERT_AGENT_TRACE_CONTENT=true`. Enable this
only for data and a receiver approved for those contents. The initial user
message includes the alert JSON and scenario instructions, including any
internal URLs and labels. Tool arguments, successful text results, and the
accepted report or status text may contain sensitive data. They are not
automatically scrubbed. Binary attachments, rejected drafts, transport credentials and raw exception strings are excluded.

Individual content attributes over 32 KiB are omitted with
`ego.input.truncated=true`. The accepted report is emitted on the root
invocation. Each attempt at the optional explanation produces a tool-free
`chat` span with `alert_agent.stage=briefing`. The root counter
`alert_agent.briefing_attempts` is separate from `alert_agent.report_attempts`. The root attribute `alert_agent.briefing` records
`accepted`, `withheld`, `budget`, `context`, `interrupted`, `incomplete` or
`invalid`. Go renders both outputs. The agent does not run
an external evaluator, apply changes from Ego or persist a second session store.

## What to inspect

| Span | Signals |
| --- | --- |
| `invoke_agent` | Scenario, stage, outcome, tool attempts, usable observations, numeric matches, skipped calls, corrections, accepted findings, last rejection reason, screenshot-only result, summary status |
| `chat` | Stage, model, provider, finish reason, input and output token counts when reported |
| `execute_tool` | Name, call ID, success or failure, evidence status such as `recorded`, `empty`, `image` or `limit` |

Use the root spans with `alert_agent.stage=investigation` as the denominator.
Group by `alert_agent.scenario` and service version. Compare the share with
`alert_agent.correction_requested=true` and the share of those that have
`alert_agent.correction_success=true`. `alert_agent.report_attempts` counts submitted drafts after evidence collection.
`alert_agent.measurement_fallback=true` means Go extracted verified readings
after the last rejected draft. This does not count as a successful correction.
Inspect `alert_agent.rejection_reason`
for `invalid_report`, `evidence_mismatch` and `unverified_number`.
`alert_agent.findings` counts accepted observations and calculations.
`alert_agent.skipped_calls` includes deferred submissions and over-budget calls.
`alert_agent.summary=rendered` identifies local rendering, including a short
fallback when no selected observation fits. These signals measure validation
behavior. Review known cases separately for relevance and causal accuracy.

For accepted reports, `alert_agent.diagnosis` records the
[diagnosis status](agent-loop.md#diagnosis). A successful investigation
can have an unresolved cause. Filter for `alert_agent.outcome=ok` with a
diagnosis when measuring the share of conflicting reports. Image-only runs
have no diagnosis. `alert_agent.hypotheses` and `alert_agent.missing_evidence`
count submitted hypotheses and gaps. `alert_agent.conflicts` counts selected
findings with a conflicting sample plus hypotheses with counterevidence.
Two selected sides of a mismatch can each contribute to this count. These
attributes contain no free text from the investigation.

The root counts the direct observations selected for the final report
in `alert_agent.recent_samples`, `alert_agent.historical_samples`,
`alert_agent.before_alert_samples`, `alert_agent.undated_samples`,
`alert_agent.future_samples` and `alert_agent.invalid_timestamps`.
The [time check](agent-loop.md#measurement-time) assigns one category
per observation. Calculations do not increase these counters.

When a report qualifies for [review](agent-loop.md#planning-and-stopping),
`alert_agent.review_reason` is `conflict`, `freshness`, `missing`, `single_query` or
`alternative`. The root's `alert_agent.review_outcome` explains the decision.

| Outcome | Meaning |
|---|---|
| `revised` | Accepted a validated revision citing the new evidence |
| `finished` | Model chose to finish without another check |
| `budget`, `no_tools`, `context` | No room or eligible tool for the next step |
| `invalid_plan`, `repeat` | Declined an invalid or repeated request |
| `no_evidence`, `unused` | No usable new observation or no qualifying update |
| `interrupted`, `truncated`, `invalid_revision` | Optional step failed |

Use chat stages `review` and `review_final` to measure the incremental
token cost. A revision is a change in the accepted report. Evaluate its
quality separately against labelled examples.

The root records cumulative `alert_agent.tokens`, including the final request.
`alert_agent.estimated_usage` indicates that at least one usage component was
estimated. Provider-reported counts remain on the child chat spans. Avoid
adding the root total to the child totals.

`alert_agent.finalization_reason` identifies a forced finish due to `steps`,
`tokens`, `tools`, `time` or `repeated`. For investigations that took this
path, compare `alert_agent.repeated_calls_blocked`, `alert_agent.tool_timeouts`
and `alert_agent.truncated_responses` with the final outcome. A timed-out tool
or an incomplete chat can occur inside a successful investigation.

The investigation span counts oversized evidence responses in
`alert_agent.tool_previews`, local lookups in `alert_agent.evidence_reads`
and history reductions in `alert_agent.context_compactions`. A message
can be compacted more than once. `alert_agent.tool_bytes_removed` sums
the size reductions as they happen. Reusing a shortened message does
not increment this counter. Use provider input tokens to assess cost.
Local lookups count toward `alert_agent.tool_calls` and create no MCP span.

The root fields `alert_agent.collection_retry` and `alert_agent.report_retry`
distinguish a premature submission from a correction after gathering data.
`alert_agent.scope_rejections` counts PromQL requests blocked locally and
responses discarded for mismatched labels. A locally blocked request counts
against the tool budget and creates no MCP execution span.

## Local verification

`go test ./internal/agent -run TestInvestigationOTLP` sends synthetic data only
to an in-process receiver. It checks the bearer header, OTLP protobuf envelope,
parentage, conversation grouping, usage, correction events, accepted output
and the absence of payloads in metadata mode. It requires no running Ego server.
