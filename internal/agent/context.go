package agent

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/tsisar/alert-agent/internal/llm"
)

// Message positions belong to the append-only investigation transcript.
// Model-supplied call IDs can repeat and tool bodies are untrusted.
type contextWindow struct {
	views                                 map[int]*evidenceView
	previews, reads, compactions, removed int
	overhead                              int // provider-reported prompt tokens above the previous estimate
}

const historyBytes = 1024

func (w *contextWindow) prepare(req *llm.ChatRequest, limit int) error {
	// Avoid changing earlier requests retained by a provider or recorder.
	req.Messages = slices.Clone(req.Messages)
	batches := 0
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == llm.RoleAssistant && len(req.Messages[i].ToolCalls) > 0 {
			batches++
		}
		if batches >= 2 {
			w.compact(req.Messages, i, historyBytes)
		}
	}

	available := limit - req.MaxTokens - w.overhead
	tight := limit > 0 && estimateTokens(req) > available
	if len(req.Tools) > 0 && req.Tools[len(req.Tools)-1].Name == submitReport && len(w.views) > 0 && (w.previews > 0 || w.compactions > 0 || tight) {
		// The report tool stays last. A forced final turn must stay tool-free.
		last := len(req.Tools) - 1
		req.Tools = slices.Concat(req.Tools[:last], []llm.Tool{readTool(), req.Tools[last]})
	}
	if limit > 0 {
		if err := w.fit(req, available); err != nil {
			return err
		}
	}
	for i := range req.Messages {
		if v := w.views[i]; v != nil {
			v.expose()
		}
	}
	return nil
}

func (w *contextWindow) fit(req *llm.ChatRequest, available int) error {
	// Include the alert, instructions, calls, tool schemas and output reserve.
	// JSON string length differences account for escaping in tool messages.
	data, _ := json.Marshal(req)
	excess := len(data) - 3*available
	// Keep a few complete fields when a full history page barely misses the limit.
	for _, size := range []int{historyBytes, historyBytes / 2, 0} {
		for i, msg := range req.Messages {
			if excess <= 0 {
				return nil
			}
			if w.compact(req.Messages, i, size) {
				before, _ := json.Marshal(msg.Content)
				after, _ := json.Marshal(req.Messages[i].Content)
				excess -= len(before) - len(after)
			}
		}
	}
	if excess > 0 {
		return fmt.Errorf("%w: estimated request and output reserve exceed context limit", ErrIncompleteReport)
	}
	return nil
}

func (w *contextWindow) compact(messages []llm.Message, i int, size int) bool {
	m := &messages[i]
	if m.Role != llm.RoleTool || len(m.Content) <= size {
		return false
	}
	warning := ""
	if strings.HasPrefix(m.Content, repeatWarning) {
		warning = repeatWarning
		size -= len(warning)
	}
	content := "[non-evidence result omitted]"
	view := w.views[i]
	var shorter evidenceView
	if view != nil {
		shorter = *view
		shorter.shown = []selection{}
		if size > 0 {
			content = shorter.page(size)
		} else {
			content = "Evidence " + shorter.query.Source + " [omitted, use read_evidence]"
		}
	}
	content = warning + content
	if len(content) >= len(m.Content) {
		return false
	}
	if view != nil {
		view.shown = shorter.shown
	}
	w.removed += len(m.Content) - len(content)
	w.compactions++
	m.Content = content
	return true
}
