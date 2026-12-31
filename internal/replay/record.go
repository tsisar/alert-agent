package replay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/tsisar/alert-agent/internal/agent"
	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/alert-agent/internal/model"
	"github.com/tsisar/alert-agent/internal/scenario"
	"github.com/tsisar/extended-log-go/log"
)

// Recorder takes exactly one investigation per explicit opt-in. It keeps
// credentials, notification destinations and binary attachments out of the
// file. Prompts, alerts, tool outputs and model turns are sensitive.
type Recorder struct {
	path  string
	taken atomic.Bool
}

func NewRecorder(path string) (*Recorder, error) {
	if dir, err := os.Stat(filepath.Dir(path)); err != nil || !dir.IsDir() {
		return nil, errors.New("recording directory does not exist or is inaccessible")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("replay path exists or is inaccessible")
	}
	return &Recorder{path: path}, nil
}

func (r *Recorder) Start(p *model.WebhookPayload, sc *scenario.Scenario, system, modelName string, briefing bool, provider llm.Provider, tools agent.ToolExecutor) (llm.Provider, agent.ToolExecutor, func()) {
	if !r.taken.CompareAndSwap(false, true) {
		return provider, tools, func() {}
	}
	s := &session{
		Provider: provider, ToolExecutor: tools,
		data: Case{
			Name: sc.Name, Alert: *p, Scenario: sc.Name, Prompt: sc.Prompt,
			System: system, Model: modelName, Priority: sc.Priority, Timeout: sc.Timeout.String(),
			SendImages: sc.SendImages, Tools: tools.Tools(), Briefing: briefing,
		},
	}
	return s, s, func() {
		if err := s.save(r.path); err != nil {
			log.Warnf("replay recording skipped: %v", err)
			return
		}
		log.Info("One private replay recorded. Review and label it before scoring.")
	}
}

type session struct {
	llm.Provider
	agent.ToolExecutor
	data       Case
	size       int
	incomplete bool
}

func (s *session) ChatCompletion(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	resp, err := s.Provider.ChatCompletion(ctx, req)
	if err != nil || resp == nil {
		s.incomplete = true
		return resp, err
	}
	s.data.AsOf = time.Now().UTC()
	s.size += len(resp.Content)
	for _, tc := range resp.ToolCalls {
		s.size += len(tc.Arguments)
	}
	if s.size <= maxCaseBytes {
		s.data.Turns = append(s.data.Turns, *resp)
	}
	return resp, nil
}

func (s *session) CallTool(ctx context.Context, name string, args json.RawMessage) (*llm.ToolResult, error) {
	res, err := s.ToolExecutor.CallTool(ctx, name, args)
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	call := Call{Tool: name, Arguments: args}
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		call.Error = "timeout"
	case err != nil || res == nil:
		call.Error = "error"
	default:
		call.Content = res.Content
		for _, img := range res.Images {
			if len(img) > 0 {
				call.Images = append(call.Images, fmt.Sprintf("%x", sha256.Sum256(img)))
			}
		}
	}
	s.size += len(args) + len(call.Content)
	if s.size <= maxCaseBytes {
		s.data.Calls = append(s.data.Calls, call)
	}
	return res, err
}

func (s *session) save(path string) error {
	if s.incomplete || s.size > maxCaseBytes || s.data.validate() != nil {
		return errors.New("incomplete or unsupported recording")
	}
	data, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil || len(data) > maxCaseBytes {
		return errors.New("invalid or oversized recording")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}
