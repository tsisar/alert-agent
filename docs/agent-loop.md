# Agent loop and evidence checks

Every scenario runs through the same Go agent. A scenario supplies instructions,
a tool filter, a time budget, priority and delivery settings. The code does not
dispatch by scenario name, service, metric or data source.

## Investigation

1. Load prompts from the database. Resolve the scenario's allowed tools against
   the registered MCP names. An empty filter exposes all registered tools.
   Prefer fully qualified names such as `server__lookup`. For older filters a
   short name is accepted only when it resolves uniquely. Unknown and ambiguous
   entries are excluded. Execution checks the same list shown to the model.
   An empty effective set stops the investigation before the first model call.
2. Send the alert, scenario and time budget to the model. The system prompt
   includes shared instructions for citing measurements and requesting arithmetic.
   OpenAI-compatible endpoints receive `tool_choice=required` on the first
   turn and while all attempts have been rejected by the scope check.
   Anthropic uses forced tool selection unless adaptive thinking is enabled.
   Provider signatures stay with their tool calls. The evidence checks apply
   to both providers. Report, review and status turns can still finish
   without a tool call.
3. Execute up to ten tool calls per turn. Each call ID receives a response.
   Over-budget calls get an explicit refusal. A submission mixed with other
   calls is deferred until the model has read the results. The model sees
   usable responses prefixed with `Evidence s1`, `Evidence s2`, etc. Rejected
   sources have no ID. Large responses use a [partial view](#large-tool-results).
4. After the first usable response, offer the local `submit_report` tool.
   Accept its arguments as a standalone call or the same JSON as the entire
   content of a complete `stop`. Both paths use the same local checks. No
   provider-specific schema option or extra MCP server is required. A rejected
   answer before usable evidence gets one correction. After gathering
   evidence, the agent can submit up to
   `investigation.max_report_attempts` drafts (default 5 including the first).
   Validation stops at the first success. Each retry reuses the existing
   evidence and receives the validation reason without the rejected text.
   Tool calls and the optional review have separate counters. The original
   deadline applies to every attempt. After 20 turns the agent can only
   submit reports without tools. A truncated response cannot authorize
   publication.
5. After the first valid report, the agent may perform one targeted check.
   The server requests a [brief explanation](#incident-briefing) when the
   evidence and remaining budget allow. Go renders the document and summary
   from validated findings. If the report cannot
   be validated, the configured Slack and Telegram destinations receive
   the original alert plus `grafana-alert.json`. This also applies to a timeout
   or missing evidence. An independent observation from a complete, scoped
   series may accompany the alert. The screenshot-only path uses a fixed
   caption. A timeout can include completed captures when enabled.

## PromQL scope

For `query_prometheus` (including namespaced and gateway tools) a selector template
such as `max(used{tenant="{account}"})` in the scenario binds the matcher
key `tenant` to the alert's shared value. Conflicting firing instances do
not establish a single value. With a binding, every vector selector must
use an equality matcher for that value. The PromQL parser checks the entire
expression before dispatch, including joins and nested functions. A blocked
request consumes a call attempt and receives a tool response with its own ID.
No recording or observation is created for the blocked call.

A scenario with a single binding can declare an exact alternative for a
resource with a dedicated unlabelled metric. The following line permits
one expression when the shared tenant is `green`.

```text
If {account} is "green": Query min(last_over_time(green_remaining[7d]))
```

The alias must match the selector placeholder. The conditional may have a
list marker, an explanatory sentence before `Query` and an explanation
after a spaced em dash. Keep the expression on that line. The agent only
uses this syntax in the trusted scenario. It cannot infer exceptions from
arbitrary prose or alert annotations. A modified expression must pass the
ordinary matcher checks.

Explicit contradictions with group labels also block a query. A response
with conflicting `metric` or `labels` fields is discarded before assigning
an evidence ID. Aggregations may drop labels. Without a template binding,
the agent cannot establish ownership of an unlabelled result. This check
does not establish metric semantics or apply PromQL rules to other tools.

## Planning and stopping

The same agent starts with the scenario question and a low-cost observation.
It considers which other explanation would fit the data and which check
could distinguish the alternatives. If the first valid report needs more
evidence, Go chooses one review goal in priority order.

| Signal | Review goal |
|---|---|
| Conflicting evidence | Check the discrepancy for the same scope and time |
| Missing current measurement | Seek a recent sample for the same subject when current state matters |
| Missing evidence | Address the most consequential gap |
| Hypothesis supported by one query | Test another explanation |
| Hypothesis supported by several queries | Look for counterevidence |

Observations and source attribution without freshness gaps or conflicts, and
image-only reports finish immediately. Disable the optional check globally
with `INVESTIGATION_REVIEW_ENABLED=false`.

The review can use `read_evidence` when already offered, or a scenario tool
with MCP `readOnlyHint=true` and no positive `destructiveHint`. Panel captures
are excluded. Tools without these annotations remain available during the
original investigation. Hints are declarations by the server. Keep tool
permissions and credentials scoped to the intended audience.

If there is no eligible tool or insufficient budget, the initial validated
report stands. Otherwise the model can reply `DONE` or request a single new
check. Reordered arguments still count as the same query. A local page must
reveal a previously unseen entry. The check shares the original tool, step,
context, time and cumulative token limits. The agent estimates room for two
model turns before starting. The decision uses up to 1,024 output tokens.
Only a useful result prompts a second, tool-free turn for the revised JSON.

A revision must pass the same validation, keep the original direct references
including subjects and line numbers, cite new evidence and preserve at least
the original conflict count. A declined check, a failed optional request or
an unusable revision leaves the initial validated report in place. Cancellation
of the investigation itself still stops delivery. The review cannot recurse
and is separate from the correction of an invalid initial submission.

## Large tool results

The agent indexes each successful response once. The model receives at most
`investigation.max_tool_result_bytes` per tool message (12 KiB by default).
Structured results list the admitted values with copyable JSON pointers,
even for short responses. Timestamp/value pairs mark the second element
as the sample value. Plain text and root scalars retain the `sN#` convention.
A partial view preserves original pointers and one-based line numbers. Keys are sorted within objects and
arrays keep their original order. An oversized line is skipped in full.
Narrow the MCP query when a value cannot fit. A partial view cannot establish
a total or prove that a value is absent.

When results are shortened, the model can call `read_evidence` to search
the current investigation's admitted fields without another MCP request.
For example, `{"source":"s1","contains":"/data/47/"}` selects matches in
the pointer or value, using case-sensitive literal matching. To continue,
reuse the same filter and pass the returned `offset` (matching entries to
skip). Reads retain the original source ID and consume the normal tool and
repeat budgets. Only values, subjects and lines shown to the model can be
selected for a report. A previously shown reference stays valid after
compaction. Go still resolves the unit and timestamp from the original row.

After two newer tool batches, older messages over 1 KiB are compacted.
These defaults also apply with `llm.context_limit: 0`. A positive limit
enables an additional estimate for the entire request starting on the first
turn. It includes schemas, messages, system instructions and a reserve of
`llm.max_tokens`. The agent uses three JSON bytes per input token and adds
any excess measured by the provider on the previous turn. It shortens tool
messages oldest first, including the latest batch if necessary, and retains
all call IDs. If the estimate still exceeds the window, the run stops with
`incomplete`. Provider tokenization can differ from this estimate.

## Investigation limits

The [configuration](configuration.md) applies to every scenario. Each run
starts with fresh counters and a fresh history of tool results.

- The default budget is 40 tool attempts in total and at most ten per turn.
  Failed attempts, local evidence reads and cached panel lookups count. Refusals and
  `submit_report` do not consume tool attempts.
- The soft budget of 150,000 tokens counts prompt and completion usage across
  all investigation requests. It includes replayed messages. Missing usage
  is estimated separately for each component at three JSON bytes per token.
  Once the threshold is reached, no further MCP tools run. The request that
  crosses the limit and the remaining report attempts can exceed it. Set `llm.max_tokens`
  separately to limit individual responses.
- Each MCP call has a 30-second deadline including contention for its MCP client.
  The agent reserves 10% of the initial remaining scenario time, capped at
  ten seconds, for the report after tool use. Cancellation is cooperative.
  Results arriving after the deadline cannot be used as evidence. A per-call
  timeout leaves the investigation free to try another query if time remains.
- For each tool and normalized JSON argument object, two consecutive identical
  outputs block further repeats in this investigation. A changed result resets
  the count. Repeated errors and empty results are compared by outcome category.
  Successful screenshots use their separate per-run cache. An entire batch
  blocked by the repeat check ends tool use. Raise the threshold if a scenario
  intentionally polls for changes.
- A response cut off with `finish_reason=length` is discarded with all its
  proposed tool calls. One fresh attempt is allowed within the existing
  budgets, independently of the report correction. A second truncation or
  truncation on the final request stops the investigation.

With usable evidence, reaching a collection budget disables tools for the
remaining report attempts. The same evidence checks apply throughout. Without observations
or screenshots, the handler forwards the original alert and skips the final request.

## Report contract

For a tool response marked `Evidence s1` with the following body

```json
[{"service":"api","cpu_percent":12},{"service":"worker","cpu_percent":95}]
```

a valid submission is

```json
{
  "findings": [
    {"id":"a","subject_ref":"s1#/0/service","value_ref":"s1#/0/cpu_percent"},
    {"id":"b","subject_ref":"s1#/1/service","value_ref":"s1#/1/cpu_percent"},
    {"id":"ratio","op":"div","left_id":"b","right_id":"a","places":1}
  ],
  "summary_ids":["b"],
  "hypotheses":[{"text":"Possible contention","finding_ids":["b"]}],
  "missing":["Historical baseline"]
}
```

For an alert named HighCPU, the chat message includes the worker reading
as **95%** with its time marked unknown. Exact observations, source references
and the calculation remain available in a private replay. Only the document
contains hypotheses and missing information. Both note types must contain
printable text without numeric characters. Hypotheses need supporting IDs.
Unknown fields, repeated finding IDs, missing references, cross-row subjects
and model-written summaries reject the submission.

A draft is limited to 64 KiB, 64 findings and 16 notes. IDs start with a
letter and can contain ASCII letters, digits, underscores and hyphens, up to
32 characters. The model selects findings by ID. By default the agent prefers
the first recent finding eligible for chat, then falls back to the first finding.

## Incident briefing

After validation and review, the server may ask the same model for an English
description of the reported symptom, a conditional risk and an open diagnostic
question. The request contains the alert title, a multiple-resource indicator
and up to twelve selected readings with local IDs, fields, values and freshness
labels. The application supplies the resource identifiers and times in the
rendered report. The model has no tools or investigation history.

A malformed, incomplete or rejected explanation gets another attempt using
the same readings and a fixed correction. The agent does not resend rejected
text or repeat MCP queries. This stage has its own attempt counter capped by
`investigation.max_report_attempts` (five by default). All attempts together
have at most fifteen seconds, subject to the remaining token and turn limits,
the investigation deadline and the age of recent samples.

The application rejects malformed responses, unknown or repeated support IDs,
digits, markup and common unsupported claims in prose. It checks scope
qualifiers against the title. These checks cannot prove a qualitative inference.
Conflicts, stale evidence without recent samples and measurement recovery
skip this request. A missing or rejected explanation leaves the validated
observations available. It does not trigger another investigation.

Chat lists at most six short readings. When the subject is omitted or names
a device or mount, the renderer can recover a visible resource label from the
same record. The attachment retains the original device or mount, measurement
times in UTC and any evidence gaps. Logs and internal JSON pointers stay out
of ordinary notifications. The original-alert fallback is unchanged.

## Measurement time

Go checks each selected observation against the time of report validation.
The default maximum age is five minutes. Set `investigation.max_sample_age`
to a positive duration appropriate to the collection interval. The agent
also checks the latest known `startsAt` among firing alerts in the group.
A sample must be at or after every known firing start to qualify as recent
for the shared summary. Resolved alerts do not move this boundary.

The agent reads sibling `timestamp` fields and timestamps in `value` or
`values` pairs. Supported formats include RFC 3339 with an explicit zone,
Unix seconds with up to nine fractional digits, and integer milliseconds,
microseconds or nanoseconds with 13, 16 or 19 digits respectively. Receipt
time and timestamps embedded in unstructured log text cannot establish age.

- Future, malformed, pre-alert and historical samples stay in the document.
  Chat omits them. When all selected measurements are excluded, chat warns
  that no recent sample was selected.
- A newer usable point in the same `values` series supersedes an older one,
  even if the points are unordered. Repeated queries also supersede older
  readings at the same pointer with matching unit and record context.
- An observation without a recognized time field can still be useful.
  Its summary and report explicitly say `time unknown`.
- Calculations inherit the most restrictive time classification of their
  operands. Historical baselines remain available for comparison.
- If the selected timed evidence is ineligible and no recent observation
  exists, the agent can perform one [freshness check](#planning-and-stopping).
  A source attribution outside the window also triggers this check.
  An earlier report reused after review is checked again for expired samples.

## Diagnosis

The report separates observations, hypotheses, missing evidence and root
cause. The agent derives the diagnosis from the submitted references.
There is no model-supplied confidence score or confirmed state.

Each hypothesis needs direct observations in `finding_ids`. Use optional
`counter_ids` for observations that challenge the same explanation.
For example, if observation `a` shows a growing backlog and `b` shows the
consumer is keeping up, the model can submit this hypothesis.

```json
{"text":"Consumer slowdown","finding_ids":["a"],"counter_ids":["b"]}
```

Both lists must refer to distinct direct observations within that hypothesis.
A calculation, a renamed copy or a repeated identical observation cannot
serve as another supporting or opposing finding. The comparison uses the
normalized query, pointer, sample time, selected line and value. The same
query with reordered JSON object keys still counts once.

For a source that explicitly provides a textual `root_cause` or `rootCause`
field, select the complete field as a finding and optionally set
`root_cause_id` to that finding's ID. The report attributes the statement
to its source. The chat summary omits those fields. An ordinary measurement,
calculation or excerpt cannot fill this role. Other possible causes belong
in hypotheses.

The first applicable rule determines the diagnosis.

| Condition | Status |
|---|---|
| A repeated sample disagrees or a hypothesis has counterevidence | `conflicting` |
| Missing evidence, a freshness gap or an outdated source attribution | `insufficient` |
| A source claim is explicitly referenced by `root_cause_id` | `source_reported` |
| A hypothesis cites support from multiple distinct tool queries | `hypothesis` |
| Each hypothesis relies on a single query | `insufficient` |
| Only observations or calculations were submitted | `observations_only` |

For each selected sample with a timestamp, the agent checks other stored
responses to the same tool and normalized arguments. It compares the exact
pointer, sample instant, unit, sibling fields and direct `metric` and `labels`
fields. Equivalent decimal values such as `12` and `12.0` agree. A mismatch
adds a source reference to the document even when the model selected only
one reading. Chat shows a conflict warning without selecting a value.

This check deliberately skips comparisons across queries, shifted array
indices, different times and missing timestamps. For these cases the model
can cite counterevidence explicitly. Query diversity alone cannot establish
independence, relevance or causality. Review the observations and their
relationship to the incident.

## What counts as evidence

Each run keeps tool names, call IDs, arguments, UTC receipt times, original
responses and an index of eligible scalar values. Receipt time is independent
of measurement time. Duplicate numbers retain separate origins. The run
budgets 8 MiB for responses, arguments and indexed paths, 65,536 numeric
matches and 65,536 scalar fields. An oversized response is excluded as a
whole. These limits do not bound total process memory.

References use a run-local ordinal, `#` and a JSON Pointer from the original
root. Include envelope keys, escape `~` as `~0` and `/` as `~1`. For a
plain text result use `s1#` and optionally a one-based `line` to quote one
complete line. Selected values must be printable and at most 1,024 bytes.
Narrow large queries. The agent prefers structured MCP content, follows
`result`, `results`, `data` and `items` envelopes, and excludes recognized
failures, empty results, metadata outside the payload and screenshots.

Subjects must belong to the same record, including nested `metric` or
`labels` fields. For `value` or `values` timestamp/value pairs the renderer
keeps the source timestamp and looks up labels on the parent series.
Explicit sibling `unit` and `timestamp` fields provide additional context.
Replay findings preserve exact field names and units. For display, explicit
percentage fields and simple PromQL ratios of the form `100 * metric / metric`
with the same metric name are shown as percentages rounded to two decimals.
A threshold in the alert title alone never determines a unit.

## Calculations and limitations

Use earlier direct findings as operands for `round`, `add`, `sub`, `mul`,
`div` and `percent`. Round takes only a left operand. Percent computes
100 times left divided by right. Values must be decimal scalars of at most
64 characters with exponents from −308 to 308. Arithmetic uses exact
rationals until rounding to zero through nine decimal places. Zero divisors
and nested calculations are rejected. Binary operations other than
multiplication require matching explicit unit fields.

A valid reference does not prove that the model chose a relevant query,
time window, operand order or explanation. Source text can be sensitive.
Scope the MCP tools and their results to the destination audience.

## Prompts and status notifications

The system prompt includes the shared report contract. Scenario instructions
still control what to investigate. The legacy summary prompt stays in storage
for compatibility and is unused. Existing custom prompts are preserved.
Remove old Markdown output instructions or inline calculation templates from
custom prompts to reduce conflicting instructions.

Paused and resolved notifications bypass investigation. A shared
`grafana_state_reason=Paused` takes precedence over `status=resolved`.
A resolution due to `NoData` produces a fixed message that explicitly leaves
recovery unconfirmed. Model-generated status text must use the expected
status prefix and its numbers must be present in alert labels.
