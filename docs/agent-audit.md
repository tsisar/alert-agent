# Investigation audit

Scope at `c0c4ffc` covers tool selection, argument handling, evidence
admission, local reads, report validation, review, rendering and replay.
The checks below use local fixtures. They measure specific failure modes,
not production accuracy.

| Boundary | Reproduced failure | Regression check |
| --- | --- | --- |
| Tool result | A later duplicate field could hide an error or change a value. A truncated JSON envelope could be cited as plain text. | TestAmbiguousEvidence |
| Report and local reads | Duplicate fields, including case aliases, could silently redirect a reference. | TestAmbiguousEvidence |
| Hypothesis | The same sample in epoch and RFC 3339 form could challenge itself. | TestEquivalentSampleCannotChallengeItself |
| Tool failure | A short transport error could forward a private URL to the model. | TestToolErrorPrivate |

The evidence parser rejects duplicate keys, malformed object and array
envelopes, and JSON deeper than 128 levels. Plain log lines such as
`[WARN] ...` remain usable. The duplicate check runs on text available to
the agent. Values already decoded by the MCP SDK into structured Go objects
can have lost duplicate keys or numeric precision before this boundary.

## Remaining risks

- MCP arguments pass through a float64 conversion and parts of the input
  schema are dropped during discovery. Validate requests against advertised
  schemas and retain exact literals through dispatch.
- A validated reference establishes the origin of a value. Relevance of
  the chosen query, resource and time range still requires review. Different
  requests may also read the same underlying data.
- The first valid draft survives a failed optional check. Review outcomes
  and the report's explicit uncertainty matter when scoring investigations.
- Full captures contain sensitive content. Existing Grafana payloads can
  test alert ingestion but cannot reconstruct historical MCP state.
  Keep offline checks separate from live model measurements.
