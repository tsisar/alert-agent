package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/tsisar/alert-agent/internal/llm"
)

const seriesQuery = `{"measurement":"queue","fields":["depth"],"tags":{"region":"east","service":"checkout"},"aggregate":"last"}`
const seriesData = `{"rowCount":2,"truncated":false,"tables":[{"result":"_result",
"columns":["_time","_field","_value","_measurement","service","region","replica"],
"rows":[[100,"depth",12,"queue","checkout","east","a"],[600,"depth",17,"queue","checkout","east","a"]]}]}`

func TestSeriesReportRequiresScopedEvidence(t *testing.T) {
	p := testPayload()
	p.Alerts[0].Labels["service"] = "checkout"
	for _, tc := range []struct {
		name, body, args string
	}{
		{"single", seriesData, seriesQuery},
		{"ambiguous", seriesData, seriesQuery},
		{"partial", seriesData, seriesQuery},
		{"truncated", strings.Replace(seriesData, "false", "true", 1), seriesQuery},
		{"wrong count", strings.Replace(seriesData, "Count\":2", "Count\":3", 1), seriesQuery},
		{"wrong resource", strings.ReplaceAll(seriesData, "checkout", "other"), strings.ReplaceAll(seriesQuery, "checkout", "other")},
		{"wrong query", seriesData, strings.Replace(seriesQuery, "east", "west", 1)},
		{"unscoped", seriesData, strings.Replace(seriesQuery, `,"service":"checkout"`, "", 1)},
		{"mixed", strings.Replace(seriesData, `"a"`, `"b"`, 1), seriesQuery},
		{"different field", strings.Replace(seriesData, "depth", "size", 1), seriesQuery},
		{"multiple fields", seriesData, strings.Replace(seriesQuery, `"depth"`, `"depth","size"`, 1)},
		{"stale", strings.Replace(seriesData, "600", "200", 1), seriesQuery},
		{"future", strings.Replace(seriesData, "600", "801", 1), seriesQuery},
		{"out of order", strings.Replace(seriesData, "100", "605", 1), seriesQuery},
		{"duplicate time", strings.Replace(seriesData, "100", "600", 1), seriesQuery},
		{"non numeric", strings.Replace(seriesData, "17", `"unknown"`, 1), seriesQuery},
		{"average", seriesData, strings.Replace(seriesQuery, "last", "mean", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := evidence{window: sampleWindow{asOf: time.Unix(610, 0), maxAge: 5 * time.Minute}}
			call := llm.ToolCall{Name: "metrics__query_measurement", Arguments: tc.args}
			if e.record(call, &llm.ToolResult{Content: tc.body}) != "recorded" {
				t.Fatal("bad fixture")
			}
			if tc.name == "ambiguous" {
				e.record(call, &llm.ToolResult{Content: tc.body})
			}
			if tc.name == "partial" {
				e.sources[0].visible = map[selection]bool{}
			}
			got := e.seriesReport(p, 1, "Queue depth")
			if tc.name != "single" {
				if got != nil {
					t.Fatalf("reported unsafe series: %+v", got)
				}
				return
			}
			if got == nil || got.Summary != "Queue depth — service=checkout · depth=17 @ 600" || !strings.Contains(got.Report, "depth=12 @ 100") || !strings.Contains(got.Report, "region=east") || got.Diagnosis.Status != "observations_only" {
				t.Fatalf("unexpected report: %+v", got)
			}
		})
	}
}
