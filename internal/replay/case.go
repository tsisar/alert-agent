// Package replay runs the production investigation loop against local tool
// recordings. A live model is an explicit choice. MCP is always offline.
package replay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/tsisar/alert-agent/internal/agent"
	"github.com/tsisar/alert-agent/internal/jsoncheck"
	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/alert-agent/internal/model"
)

const maxCaseBytes = 16 << 20

type Case struct {
	Briefing   bool                 `json:"briefing,omitempty"`
	AsOf       time.Time            `json:"as_of,omitzero"`
	Name       string               `json:"name"`
	Alert      model.WebhookPayload `json:"alert"`
	Scenario   string               `json:"scenario"`
	Prompt     string               `json:"prompt"`
	System     string               `json:"system"`
	Model      string               `json:"model,omitempty"`
	Priority   string               `json:"priority,omitempty"`
	Timeout    string               `json:"timeout"`
	SendImages bool                 `json:"send_images,omitempty"`
	Tools      []llm.Tool           `json:"tools"`
	Calls      []Call               `json:"calls"`
	Turns      []llm.ChatResponse   `json:"turns"`
	Expect     *Expectation         `json:"expect"`
	LiveExpect *Expectation         `json:"live_expect,omitempty"`
}

type Call struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Content   string          `json:"content,omitempty"`
	Error     string          `json:"error,omitempty"`
	Images    []string        `json:"image_ids,omitempty"`
}

// Expected observations match the renderer exactly, including subject,
// metric, units and sample time. They are never passed to the provider.
type Expectation struct {
	Outcome   string   `json:"outcome"`
	Diagnosis string   `json:"diagnosis,omitempty"`
	Findings  []string `json:"findings,omitempty"`
	Summary   string   `json:"summary,omitempty"`
	Forbidden []string `json:"forbidden,omitempty"`
	Images    int      `json:"images,omitempty"`
}

func Load(path string) (Case, error) {
	f, err := os.Open(path)
	if err != nil {
		return Case{}, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxCaseBytes+1))
	if err != nil {
		return Case{}, err
	}
	if len(b) > maxCaseBytes {
		return Case{}, errors.New("case exceeds 16 MiB")
	}
	var c Case
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if !jsoncheck.Unique(b, false) || dec.Decode(&c) != nil {
		return Case{}, errors.New("invalid replay JSON or unknown field")
	}
	return c, c.validate()
}

func (c Case) validate() error {
	timeout, err := time.ParseDuration(c.Timeout)
	if err != nil || timeout <= 0 || strings.TrimSpace(c.Name) == "" || c.Scenario == "" || c.System == "" || c.Prompt == "" || c.Alert.Status != "firing" || c.Alert.Paused() {
		return errors.New("expected name, active firing alert, scenario, system, prompt and positive timeout")
	}
	names := map[string]bool{}
	for _, def := range c.Tools {
		if def.Name == "" || agent.IsLocalTool(def.Name) || names[def.Name] {
			return errors.New("invalid or duplicate tool definition")
		}
		names[def.Name] = true
	}
	if len(names) == 0 || len(c.Turns) == 0 {
		return errors.New("case needs tools and recorded model turns")
	}
	for i, call := range c.Calls {
		if !names[call.Tool] || agent.CallKey(call.Tool, call.Arguments) == "" || len(call.Arguments) == 0 {
			return fmt.Errorf("invalid tool or arguments at calls[%d]", i)
		}
		if call.Error != "" && (call.Error != "error" && call.Error != "timeout" || call.Content != "" || len(call.Images) > 0) {
			return fmt.Errorf("invalid error at calls[%d]", i)
		}
	}
	for _, e := range []*Expectation{c.Expect, c.LiveExpect} {
		if e == nil {
			continue
		}
		if e.Diagnosis != "" {
			if e.Outcome != "ok" || len(e.Findings) == 0 {
				return errors.New("diagnosis requires a successful report with findings")
			}
			switch e.Diagnosis {
			case "observations_only", "hypothesis", "insufficient", "conflicting", "source_reported":
			default:
				return errors.New("unsupported expected diagnosis")
			}
		}
		switch e.Outcome {
		case "ok":
			if len(e.Findings) == 0 && e.Images == 0 || e.Summary == "" || e.Images < 0 {
				return errors.New("successful case needs expected findings or images and an exact summary")
			}
		case "no_evidence", "no_tool_calls", "invalid_report", "evidence_mismatch", "unverified_number", "incomplete":
			if len(e.Findings) != 0 || e.Summary != "" || e.Images != 0 {
				return errors.New("rejected cases must not expect published content")
			}
		default:
			return errors.New("unsupported expected outcome")
		}
	}
	return nil
}
