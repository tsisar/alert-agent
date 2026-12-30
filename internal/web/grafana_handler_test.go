package web

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/tsisar/alert-agent/internal/llm"
)

type ruleTools struct{ offered, called string }

func (r *ruleTools) Tools() []llm.Tool { return []llm.Tool{{Name: r.offered}} }
func (r *ruleTools) CallTool(_ context.Context, name string, _ json.RawMessage) (*llm.ToolResult, error) {
	r.called = name
	return &llm.ToolResult{Content: "[]"}, nil
}
func TestGrafanaAlertsDirectAndGateway(t *testing.T) {
	for _, name := range []string{"grafana__alerting_manage_rules", "gw__grafana_alerting_manage_rules"} {
		tools := &ruleTools{offered: name}
		w := httptest.NewRecorder()
		NewHandler(nil, nil, tools).grafanaAlerts(w, httptest.NewRequest("GET", "/", nil))
		if tools.called != name || w.Body.String() != "[]" {
			t.Fatalf("tool=%s status=%d", tools.called, w.Code)
		}
	}
}
