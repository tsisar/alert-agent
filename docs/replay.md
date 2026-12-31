# Regression testing investigations

Run the production investigation loop locally with recorded model turns and
tool responses. Offline replay does not contact the LLM, MCP, OTLP, the
database or notification channels. It loads the current configuration for
context limits and investigation budgets. Each run starts with fresh state.

```sh
go run ./cmd/alert-agent replay test/replay/*.json
go test ./internal/replay -run TestRegressionCases
```

The Go test runs the fixtures during ordinary package tests. The CLI writes
JSON to stdout and exits nonzero for failed or unscored cases. Use `--show`
only in a private terminal to include the rendered report, findings and
summary. The default output contains case names, model/prompt identifiers
and quality signals. Choose non-sensitive case names and file paths.

The checked-in cases use synthetic tools and scripted model turns. The disk
case uses a reduced copy of the existing Grafana webhook example. The suite
checks cross-row mistakes, stale webhook values, invented numbers, empty
sources, operand order and time-series selection after a truncated turn.
The diagnosis cases cover [conflicting measurements](../test/replay/conflicting-sample.json),
[unsupported attribution](../test/replay/unsupported-cause.json) and
[a cause reported by a source](../test/replay/source-attribution.json).
Its pass rate measures regression behavior on these inputs. It cannot
estimate accuracy in production.

[Reviewing an alternative](../test/replay/review-alternative.json) shows
how a provisional report, a targeted tool request and a final JSON response
fit into one recording. The score exposes `review_reason` and `review_outcome`
when review is enabled and applicable. Tool definitions preserve `ReadOnly`
for eligible MCP tools. Older recordings without that hint cannot enable
new MCP checks during review. Keep the review setting consistent with the
recording to avoid missing or unused turns.

The [scoped series case](../test/replay/scoped-series-recovery.json) uses
synthetic metrics to reproduce a premature report, a query for a different
resource and a mistaken reference. Check `collection_retry`, `report_retry`
and `scope_rejections` in the score. Blocked requests appear in the model
turns only. An older recording containing tool results for newly blocked
requests can fail the unused-recording check.

The [freshness case](../test/replay/freshness-review.json) checks a cached
pre-alert reading and a later measurement. The optional top-level `as_of`
field pins the measurement clock for replay, including live comparisons.
New recordings use the time of the last recorded model response. Older
cases without a reference time cannot establish current age. They still
check known alert starts. Tool timeouts and deadlines use the live clock.
The score's `freshness` object counts the selected direct observations by
[time classification](agent-loop.md#measurement-time).

The per-case fields `tool_previews`, `evidence_reads`, `context_compactions`
and `tool_bytes_removed` use the same definitions as the [trace counters](tracing.md).
Keep the complete MCP result in `calls`. Local `read_evidence` requests belong
only in model turns. Replay rebuilds each page from the source, so changing
the byte limit can change which references are visible to a scripted model.

New server recordings set `"briefing": true` to enable the optional English
explanation. Include all its model turns in order, including any rejected
drafts. The score includes `briefing` and `briefing_attempts`. A recording
from a previous prompt version may need a new answer if the current checks
reject the recorded explanation.
Older files omit the flag and keep their original summary format. Exact
findings remain independent of display rounding.

## Record one firing investigation

Recording is off by default. To collect one case in an approved environment,
start the server with a new file path in a private writable directory outside
the checkout and Docker build context.

```sh
alert-agent serve --record-replay /private/alerts/example.private.replay.json
```

This is normal server mode, including normal notifications. The first
investigation reaching tool setup claims the recorder. Concurrent and later
investigations are ignored. Each server process has its own recorder. Remove
the flag after use. The file is created exclusively with mode 0600. A
pre-existing file is never overwritten. Oversized or incomplete captures
are skipped with a warning. A recording failure does not block delivery.

**Treat every recording as sensitive.** It includes the alert, prompts, allowed
tool definitions, tool arguments, result text, and model turns including
rejected drafts. Any of these can contain private data or secrets. The
recorder omits provider configuration, provider thinking blocks, scenario
delivery channels and raw transport errors. Screenshots become image identifiers for attachment
deduplication. Content capture for Ego is independent. No redaction of
free text or automatic retention policy is provided. Restrict access,
sanitize copies before sharing, and remove files when finished.

## Review and score a case

Files are strict JSON up to 16 MiB. See the [cross-row example](../test/replay/cross-row-correction.json).
New recordings have `expect: null` and are unscored. Run an offline inspection
with `--show`, check original tool data independently, and label the case.
Avoid treating a model's own draft as the reference answer.

```json
{
  "expect": {
    "outcome": "ok",
    "diagnosis": "observations_only",
    "findings": ["service=api · cpu_percent=12"],
    "summary": "HighCPU — service=api · cpu_percent=12 (time unknown)",
    "forbidden": ["cpu_percent=95"],
    "images": 0
  }
}
```

- Successful cases require an exact summary and an exact set of rendered
  findings or an image count. Finding order can vary. Duplicate counts,
  signs, labels, precision, units and sample times matter. `forbidden`
  checks case-insensitive substrings throughout the report and summary.
- For reports with findings, add `diagnosis` to check the exact
  [status](agent-loop.md#diagnosis). Omit it to keep an existing case focused
  on findings and summary. The score also reports counts in `hypotheses`,
  `missing_evidence` and `conflicts` even without `--show`.
- To require withholding a report, set only the expected outcome to
  `no_evidence`, `no_tool_calls`, `invalid_report`, `evidence_mismatch`,
  `unverified_number` or `incomplete`. Transport failures cannot count as
  successful rejections.
- `calls` matches tool names and canonical JSON arguments, including exact
  numeric literals. Reordered object keys are accepted. Independent queries
  can run in any order. Repeated requests consume their recorded results in
  sequence. A missing response fails the case, even if the agent recovers.
  Offline replay also detects unused calls or model turns. Local refusals
  and panel cache hits consume no MCP response.
- A new candidate may need different queries. Treat misses as recording
  coverage gaps and review them separately from incorrect conclusions.
  Replay never falls back to a live MCP server. It does not reproduce network
  delays or model sampling. A recorded timeout returns a timeout immediately.

## Compare models and system prompts

`--live` explicitly enables model requests to the configured OpenAI-compatible
or Anthropic endpoint. This can incur costs and send alerts, prompts, tool definitions
and matching results to that provider. Use only approved, reviewed inputs.
The runner excludes expected results and recorded model turns from candidate
requests. All cases must be labeled.

```sh
alert-agent replay --live --model baseline --model candidate \
  --system ./prompts/current.txt --system ./prompts/alternative.txt \
  test/replay/*.json
```

The first result is the scripted offline baseline. Each model and system
prompt combination then runs against the same local responses. Omitting
`--system` uses the captured system prompt. Omitting `--model` uses the
configured model. Shared evidence rules remain in force. The optional
`live_expect` field overrides the target for live runs, for example when
the scripted model invented a number and a candidate should recover the
actual value. See [the inventory case](../test/replay/reject-invented.json).

Compare pass/fail counts, tool calls, recording misses, correction attempts,
last rejection reason and token usage. An offline token count reflects
recorded usage or an estimate, with no inference charge. Inspect each
`estimated_tokens` flag. Scoring does not judge arbitrary causal explanations.
Use independently reviewed cases and explicit forbidden phrases for those.
