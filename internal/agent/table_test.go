package agent

import (
	"errors"
	"strings"
	"testing"

	"github.com/tsisar/alert-agent/internal/llm"
)

func TestTableEvidence(t *testing.T) {
	const input = `{"data":{"flux":"range(start:-97h)","rowCount":97,"truncated":true,"tables":[
		{"result":"_result","columns":["host","_time","_field","_value"],"rows":[["a","2026-12-30T19:50:00Z","usage",12],["b","2026-12-30T19:51:00Z","usage",91.5]]},
		{"result":"other","columns":["latency","host"],"rows":[[23,"c"]]}]}}`
	var e evidence
	if e.record(llm.ToolCall{Name: "monitor__query"}, &llm.ToolResult{Content: input}) != "recorded" {
		t.Fatal("missing evidence")
	}
	view := evidenceView{src: e.sources[0], query: evidenceQuery{Source: "s1"}, original: true}
	page := view.page(4096)
	view.expose()
	for _, want := range []string{`"s1#/data/tables/0/rows/1/3" = "91.5"`, "usage", "latency", "truncated"} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %q in %s", want, page)
		}
	}
	if strings.Contains(page, "97") || strings.Contains(page, "_result") || e.numbers["97"] != nil {
		t.Errorf("admitted metadata: %s", page)
	}
	view.query.Contains = "usage"
	if filtered := view.page(4096); !strings.Contains(filtered, `"s1#/data/tables/0/rows/1/3" = "91.5"`) {
		t.Fatalf("missing measurement in column search: %s", filtered)
	}
	f := finding{Value: "s1#/data/tables/0/rows/1/3", Subject: "s1#/data/tables/0/rows/1/0"}
	got, err := e.directFact(f)
	if err != nil || got.text != "host=b · usage=91.5 @ 2026-12-30T19:51:00Z" {
		t.Fatalf("%q %v", got.text, err)
	}
	for _, bad := range []finding{
		{Value: f.Value, Subject: "s1#/data/tables/0/rows/0/0"},
		{Value: f.Value, Subject: "s1#/data/tables/1/rows/0/1"},
		{Value: "s1#/data/tables/0/rows/1/_value"},
		{Value: "s1#/data/tables/0/columns/1"},
		{Value: "s1#/data/rowCount"},
	} {
		if _, err := e.directFact(bad); !errors.Is(err, ErrEvidenceMismatch) {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestNoTableEvidence(t *testing.T) {
	for _, input := range []string{
		`{"rowCount":0,"tables":[],"flux":"limit(97)"}`,
		`{"tables":[{"columns":["x"],"rows":[],"result":"_result"}]}`,
		`{"rowCount":0,"tables":[{"columns":["x"],"rows":null,"result":"_result"}]}`,
		`{"tables":[{"columns":["x","x"],"rows":[[1,2]]}]}`,
		`{"tables":[{"columns":["x","y"],"rows":[[1]]}]}`,
		`{"tables":[{"columns":["x"],"rows":[[{"result":97}]]}]}`,
		`{"tables":[{"columns":["x"],"rows":[[97]],"error":"failure"}]}`,
	} {
		var e evidence
		if got := e.record(llm.ToolCall{}, &llm.ToolResult{Content: input}); got != "empty" {
			t.Errorf("%s: %s", input, got)
		}
	}
}

func TestNamedTableRows(t *testing.T) {
	var e evidence
	raw := `{"tables":[{"columns":["cpu"],"rows":[{"cpu":17},{"error":"timeout","cpu":99}]}]}`
	if e.record(llm.ToolCall{}, &llm.ToolResult{Content: raw}) != "recorded" || len(e.sources[0].paths) != 1 || e.sources[0].leaves["/tables/0/rows/0/cpu"].value != "17" {
		t.Fatal("named rows must retain their original pointers and error filtering")
	}
}
