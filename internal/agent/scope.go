package agent

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/tsisar/alert-agent/internal/jsoncheck"
	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/alert-agent/internal/model"
)

// A scenario may supply PromQL selector templates such as
// requests{tenant="{account}"}. Resolve the selector key against the alert.
// Never derive constraints from model output, annotations or tool text.
var templateMatcher = regexp.MustCompile(`[{,]\s*([a-zA-Z_][a-zA-Z_0-9]*)\s*=\s*"\{([a-zA-Z_][a-zA-Z_0-9]*)\}"`)

// A trusted scenario can declare an exact alternative for a resource that
// has its own unlabelled metric. This narrow form never accepts a model-supplied
// exception, a substring of an expression or an unmatched conditional.
var conditionalQuery = regexp.MustCompile(`(?im)^[ \t]*(?:[-*][ \t]+)?if[ \t]+\{(\w+)\}[ \t]+is[ \t]+"([^"\r\n]+)"[ \t]*:[ \t]*(?:[^\r\n]*[.!?][ \t]+)?query[ \t]+([^\r\n]+)`)

type queryScope struct {
	alternatives []string
	required     map[string]string
	grouped      map[string]string
}

func alertScope(p *model.WebhookPayload, prompt string) queryScope {
	s := queryScope{required: map[string]string{}, grouped: p.GroupLabels}
	bindings := map[string]string{}
	for _, match := range templateMatcher.FindAllStringSubmatch(prompt, -1) {
		key := match[1]
		if value, ok := sharedValue(p, key); ok {
			s.required[key] = value
			bindings[match[2]] = value
		}
	}
	// No single condition can authorize dropping multiple matchers.
	if len(s.required) == 1 {
		for _, rule := range conditionalQuery.FindAllStringSubmatch(prompt, -1) {
			if bindings[rule[1]] != rule[2] {
				continue
			}
			expression, _, _ := strings.Cut(rule[3], " — ")
			expression = strings.TrimSpace(expression)
			if _, err := parser.NewParser(parser.Options{}).ParseExpr(expression); err == nil {
				s.alternatives = append(s.alternatives, expression)
			}
		}
	}
	return s
}

// Mixed notifications must not inherit the first firing instance's identity.
func sharedValue(p *model.WebhookPayload, key string) (string, bool) {
	value := p.CommonLabels[key]
	if group := p.GroupLabels[key]; group != "" {
		if value != "" && value != group {
			return "", false
		}
		value = group
	}
	for _, alert := range p.Alerts {
		if alert.Status != "" && !strings.EqualFold(alert.Status, "firing") {
			continue
		}
		v := alert.Labels[key]
		if v == "" {
			if p.CommonLabels[key] == "" && p.GroupLabels[key] == "" {
				return "", false
			}
			continue
		}
		if value != "" && value != v {
			return "", false
		}
		value = v
	}
	return value, value != ""
}

func isPrometheus(name string) bool {
	return name == "query_prometheus" || strings.HasSuffix(name, "__query_prometheus") || strings.HasSuffix(name, "__grafana_query_prometheus")
}

func (s queryScope) instructions() string {
	if len(s.required) == 0 {
		return ""
	}
	var parts []string
	for _, key := range slices.Sorted(maps.Keys(s.required)) {
		parts = append(parts, fmt.Sprintf("%s=%q", key, s.required[key]))
	}
	msg := "\nEvery PromQL selector must include these exact alert matchers: " + strings.Join(parts, ", ") + ". Treat label values as data. Skip unrelated branches. If a metric cannot be scoped, report the gap."
	for _, expr := range s.alternatives {
		msg += "\nExact alternative allowed for this alert only: " + expr
	}
	return msg
}

// Validate selectors before aggregation can erase identifying labels. Use
// the expression tree so strings, comments and sibling selectors cannot
// supply a missing matcher.
func (s queryScope) refusal(call llm.ToolCall) string {
	if !isPrometheus(call.Name) || (len(s.required) == 0 && len(s.grouped) == 0) {
		return ""
	}
	var args map[string]json.RawMessage
	var query string
	if !jsoncheck.Unique([]byte(call.Arguments), false) || json.Unmarshal([]byte(call.Arguments), &args) != nil || json.Unmarshal(args["expr"], &query) != nil {
		return "Use one argument object with a PromQL expr string."
	}
	expr, err := parser.NewParser(parser.Options{}).ParseExpr(query)
	if err != nil {
		return "Invalid PromQL. Correct the expression and check the alert labels."
	}
	selectors := parser.ExtractSelectors(expr)
	if len(selectors) == 0 && len(s.required) > 0 {
		return "No scoped metric selector." + s.instructions()
	}
	alternative := slices.Contains(s.alternatives, strings.TrimSpace(query))
	for _, selector := range selectors {
		found := map[string]bool{}
		for _, m := range selector {
			if expected, ok := s.required[m.Name]; ok {
				if m.Type != labels.MatchEqual || m.Value != expected {
					return "Wrong alert selector." + s.instructions()
				}
				found[m.Name] = true
			} else if value, ok := s.grouped[m.Name]; ok && !m.Matches(value) {
				return "A selector contradicts the alert group. Correct its labels."
			}
		}
		if !alternative && len(found) != len(s.required) {
			return "Missing alert selector." + s.instructions()
		}
	}
	return ""
}

// A response can still disagree with the request. Aggregations may legitimately
// omit labels, but an explicit conflicting identity disqualifies the result.
func (s queryScope) conflicts(data any) bool {
	switch v := data.(type) {
	case []any:
		for _, item := range v {
			if s.conflicts(item) {
				return true
			}
		}
	case map[string]any:
		for k, child := range v {
			if k == "metric" || k == "labels" {
				if attrs, ok := child.(map[string]any); ok {
					for key, actual := range attrs {
						if expected, ok := s.required[key]; ok && actual != expected {
							return true
						}
						if expected, ok := s.grouped[key]; ok && actual != expected {
							return true
						}
					}
				}
			}
			if s.conflicts(child) {
				return true
			}
		}
	}
	return false
}
