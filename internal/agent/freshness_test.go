package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/alert-agent/internal/model"
)

var sampleNow = time.Unix(1700000000, 0).UTC()

func TestSampleTimeFormats(t *testing.T) {
	for _, raw := range []string{"1700000000.123", "1700000000123", "1700000000123000", "1700000000123000000", "2023-11-15T02:13:20.123+04:00"} {
		got, ok := sampleTime(raw)
		if !ok || !got.Equal(sampleNow.Add(123*time.Millisecond)) {
			t.Errorf("%s parsed as %v", raw, got)
		}
	}
	for _, raw := range []string{"", "yesterday", "2023-11-14T22:13:20", "17000000000", "170000000000", "1700000000.", "1e9", "1700000000.0123456789", "-1", "9223372036854775808"} {
		if _, ok := sampleTime(raw); ok {
			t.Errorf("accepted %q", raw)
		}
	}
}

func TestFreshnessBoundaries(t *testing.T) {
	w := sampleWindow{asOf: sampleNow, maxAge: 5 * time.Minute}
	for raw, want := range map[string]sampleAge{
		"1700000000": recent, "1699999700": recent, "1699999699.999999999": historical, "1700000000.000000001": future,
		"": undated, "bad": invalidTime,
	} {
		if got := w.classify(raw); got != want {
			t.Errorf("got %s for %s", got.label(), raw)
		}
	}
	p := &model.WebhookPayload{Alerts: []model.Alert{
		{Status: "firing", StartsAt: sampleNow.Add(-time.Minute)},
		{Status: "resolved", StartsAt: sampleNow},
		{Status: "firing", StartsAt: sampleNow.Add(-2 * time.Minute)},
	}}
	w.started = latestStart(p)
	if w.classify("1699999939") != beforeAlert || w.classify("1699999940") != recent {
		t.Fatal("wrong group start")
	}
}

func timedReport(t *testing.T, draft string, inputs ...string) *Result {
	t.Helper()
	e := evidence{window: sampleWindow{asOf: sampleNow, maxAge: 5 * time.Minute}}
	for _, input := range inputs {
		if e.record(llm.ToolCall{Name: "read", Arguments: "{}"}, &llm.ToolResult{Content: input}) != "recorded" {
			t.Fatal(input)
		}
	}
	got, err := e.validateReport(draft, len(inputs), "Alert")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestStaleDataCannotEnterSummaryThroughArithmetic(t *testing.T) {
	const draft = `{"findings":[{"id":"a","value_ref":"s1#/0/value"},{"id":"b","value_ref":"s1#/1/value"},{"id":"c","op":"sub","left_id":"b","right_id":"a"}],"summary_ids":["c","a","b"]}`
	got := timedReport(t, draft, `[{"timestamp":1699999500,"value":97},{"timestamp":1699999999,"value":12}]`)
	if got.Freshness != (Freshness{Recent: 1, Historical: 1}) || got.Summary != "Alert — /1 · value=12 @ 1699999999" || !strings.Contains(got.Report, "= -85") || strings.Count(got.Report, "(historical)") != 2 {
		t.Fatalf("%+v", got)
	}
}

func TestSameSeriesLatestPoint(t *testing.T) {
	const selectionDraft = `{"findings":[{"id":"a","value_ref":"s1#/values/1/1"}]}`
	got := timedReport(t, selectionDraft, `{"values":[["2023-11-14T22:13:19Z",12],[1699999998,97]]}`)
	if got.Freshness.Historical != 1 || got.Summary != "Alert — no recent sample selected." || !strings.Contains(got.Report, "values=97") || !got.Diagnosis.NeedsRecent {
		t.Fatalf("%+v", got)
	}
	got = timedReport(t, selectionDraft, `{"values":[[1700000001,12],[1699999998,97],[1699999999,null]]}`)
	if got.Freshness.Recent != 1 || !strings.Contains(got.Summary, "values=97") {
		t.Fatalf("%+v", got)
	}
}

func TestRepeatedSamplesUseComparableTimes(t *testing.T) {
	const draft = `{"findings":[{"id":"a","value_ref":"s1#/value"}]}`
	const first = `{"service":"api","timestamp":1699999999,"value":97}`
	got := timedReport(t, draft, first, `{"service":"api","timestamp":1700000000000,"value":12}`)
	if got.Freshness.Historical != 1 || strings.Contains(got.Summary, "97") || got.Diagnosis.Status != "insufficient" {
		t.Fatalf("%+v", got)
	}
	got = timedReport(t, draft, first, `{"service":"other","timestamp":1700000000000,"value":12}`)
	if got.Freshness.Recent != 1 {
		t.Fatal("merged unrelated samples")
	}
	got = timedReport(t, draft, first, `{"service":"api","timestamp":"2023-11-14T22:13:19Z","value":12}`)
	if got.Diagnosis.Status != "conflicting" {
		t.Fatalf("missed same-instant discrepancy %+v", got)
	}
}

func TestFutureAndMalformedTimes(t *testing.T) {
	got := timedReport(t, `{"findings":[{"id":"a","value_ref":"s1#/value/1"},{"id":"b","value_ref":"s2#/value"},{"id":"c","value_ref":"s3#/value"}],"summary_ids":["a","b","c"]}`,
		`{"value":["wrong",97]}`, `{"value":88,"timestamp":1700000001}`, `{"value":42}`)
	if got.Summary != "Alert — value=42 (time unknown)" || got.Freshness != (Freshness{Undated: 1, Invalid: 1, Future: 1}) || !strings.Contains(got.Report, "future timestamp") {
		t.Fatalf("%+v", got)
	}
}

func TestStaleAttributionCannotExplainCurrentState(t *testing.T) {
	got := timedReport(t, `{"findings":[{"id":"a","value_ref":"s1#/root_cause"},{"id":"b","value_ref":"s2#/depth"}],"root_cause_id":"a","summary_ids":["b"]}`,
		`{"timestamp":1699999400,"root_cause":"Lease expired"}`, `{"timestamp":1700000000,"depth":19}`)
	if got.Diagnosis.Status != "insufficient" || strings.Contains(got.Report, "Reported by the source") || !strings.Contains(got.Summary, "depth=19") {
		t.Fatalf("%+v", got)
	}
}

func TestReviewRechecksAgeBeforePublication(t *testing.T) {
	p, ex := reviewScenarioProvider(answer("DONE"))
	ex.imageTestExecutor = fixedResult(`{"timestamp":1699999701,"value":97}`)
	ag := New(p, ex, testLLMConfig(), testPrompts())
	ag.now = func() time.Time {
		if p.calls >= 3 {
			return sampleNow.Add(2 * time.Second)
		}
		return sampleNow
	}
	result, err := ag.Run(t.Context(), testPayload(), testScenario())
	if err != nil || p.calls != 3 || result.Freshness.Historical != 1 || strings.Contains(result.Summary, "97") {
		t.Fatalf("%+v %v", result, err)
	}
}
