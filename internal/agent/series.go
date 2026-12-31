package agent

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tsisar/alert-agent/internal/jsoncheck"
	"github.com/tsisar/alert-agent/internal/model"
)

// seriesReport builds an observations-only draft independently of the model.
// Only a complete, single series from a scoped last-value query is eligible.
// All facts still pass through the ordinary visibility and freshness checks.
func (e *evidence) seriesReport(p *model.WebhookPayload, attempts int, name string) *Result {
	if len(e.sources) != 1 || len(p.Alerts) != 1 {
		return nil
	}
	src := e.sources[0]
	if src.truncated || src.visible != nil || !strings.HasSuffix(src.call.Name, "__query_measurement") {
		return nil
	}
	var query struct {
		Measurement, Aggregate string
		Fields                 []string
		Tags                   map[string]string
	}
	args := []byte(src.call.Arguments)
	if !jsoncheck.Unique(args, true) || json.Unmarshal(args, &query) != nil || query.Measurement == "" || query.Aggregate != "last" || len(query.Fields) != 1 {
		return nil
	}
	var data struct {
		Truncated *bool
		RowCount  int
		Tables    []struct {
			Columns []string
			Rows    []json.RawMessage
		}
	}
	if json.Unmarshal([]byte(src.content), &data) != nil || data.Truncated == nil || *data.Truncated || len(data.Tables) != 1 || data.RowCount == 0 || len(data.Tables[0].Rows) != data.RowCount {
		return nil
	}
	cols := data.Tables[0].Columns
	index := make(map[string]string, len(cols))
	for i, col := range cols {
		index[col] = "/" + strconv.Itoa(i)
	}
	var subject string
	for _, tag := range slices.Sorted(maps.Keys(query.Tags)) {
		if index[tag] == "" || strings.HasPrefix(tag, "_") || query.Tags[tag] == "" {
			return nil
		}
		if v, ok := sharedValue(p, tag); ok {
			if v != query.Tags[tag] {
				return nil
			}
			if subject == "" {
				subject = index[tag]
			}
		}
	}
	if subject == "" || index["_value"] == "" || index["_time"] == "" {
		return nil
	}
	var previous time.Time
	const base = "/tables/0/rows/"
	for i := 0; i < data.RowCount; i++ {
		row := base + strconv.Itoa(i)
		val := src.leaves[row+index["_value"]]
		at, ok := sampleTime(val.timestamp)
		if !ok || !at.After(previous) || !decimalValue.MatchString(val.value) || val.column != query.Fields[0] ||
			src.leaves[row+index["_time"]].value != val.timestamp || src.leaves[row+index["_measurement"]].value != query.Measurement ||
			src.leaves[row+index["_field"]].value != query.Fields[0] {
			return nil
		}
		previous = at
		for key, suffix := range index {
			if key == "_time" || key == "_value" {
				continue
			}
			cell := src.leaves[row+suffix]
			if cell.value != src.leaves[base+"0"+suffix].value {
				return nil
			}
			if tag, ok := query.Tags[key]; ok && tag != cell.value {
				return nil
			}
			if label, ok := sharedValue(p, key); ok && label != cell.value {
				return nil
			}
		}
	}
	point := func(id string, i int) map[string]string {
		ref := "s1#" + base + strconv.Itoa(i)
		return map[string]string{"id": id, "value_ref": ref + index["_value"], "subject_ref": ref + subject}
	}
	var findings []map[string]string
	if data.RowCount > 1 {
		findings = append(findings, point("initial", 0))
	}
	findings = append(findings, point("latest", data.RowCount-1))
	// Preserve additional scope (e.g. mount or region) with exact citations.
	for _, tag := range slices.Sorted(maps.Keys(query.Tags)) {
		if index[tag] == subject {
			continue
		}
		label := point("tag"+strconv.Itoa(len(findings)), data.RowCount-1)
		label["value_ref"] = "s1#" + base + strconv.Itoa(data.RowCount-1) + index[tag]
		findings = append(findings, label)
	}
	draft, err := json.Marshal(map[string]any{"findings": findings, "summary_ids": []string{"latest"}})
	if err != nil {
		return nil
	}
	result, err := e.validateReport(string(draft), attempts, name)
	if err != nil || e.window.classify(previous.Format(time.RFC3339Nano)) != recent || result.Diagnosis.Status != "observations_only" {
		return nil
	}
	result.Report = "Verified measurements only. The model report failed validation.\n\n" + result.Report
	return result
}
