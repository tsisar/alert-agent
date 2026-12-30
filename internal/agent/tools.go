package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tsisar/alert-agent/internal/llm"
)

// ToolExecutor provides tool definitions for the LLM and executes tool calls.
type ToolExecutor interface {
	Tools() []llm.Tool
	CallTool(ctx context.Context, name string, arguments json.RawMessage) (*llm.ToolResult, error)
}

// IsLocalTool identifies reserved names that must never resolve to MCP.
func IsLocalTool(name string) bool { return name == submitReport || name == readEvidence }

// FilteredExecutor uses the same resolved names for discovery and execution.
// Only an explicitly empty input filter means all registered tools.
type FilteredExecutor struct {
	executor   ToolExecutor
	tools      []llm.Tool
	allowed    map[string]bool
	unresolved []string
}

func NewFilteredExecutor(executor ToolExecutor, allowedTools []string) *FilteredExecutor {
	var all []llm.Tool
	for _, t := range executor.Tools() {
		if !IsLocalTool(t.Name) {
			all = append(all, t)
		}
	}
	f := &FilteredExecutor{executor: executor, allowed: make(map[string]bool)}
	exact := make(map[string]bool)
	legacy := make(map[string]string)
	for _, t := range all {
		exact[t.Name] = true
		if _, short, ok := strings.Cut(t.Name, "__"); ok && short != "" {
			if _, seen := legacy[short]; seen {
				legacy[short] = "" // Ambiguous across servers.
			} else {
				legacy[short] = t.Name
			}
		}
	}
	for _, name := range allowedTools {
		switch {
		case exact[name]:
			f.allowed[name] = true
		case !strings.Contains(name, "__") && legacy[name] != "":
			f.allowed[legacy[name]] = true
		default:
			f.unresolved = append(f.unresolved, name)
		}
	}
	for _, t := range all {
		if len(allowedTools) == 0 || f.allowed[t.Name] {
			f.allowed[t.Name] = true
			f.tools = append(f.tools, t)
		}
	}
	return f
}

func (f *FilteredExecutor) Tools() []llm.Tool { return f.tools }

// Unresolved returns missing or ambiguous names in the original filter.
func (f *FilteredExecutor) Unresolved() []string { return f.unresolved }

func (f *FilteredExecutor) CallTool(ctx context.Context, name string, arguments json.RawMessage) (*llm.ToolResult, error) {
	if !f.allowed[name] {
		return nil, fmt.Errorf("tool %q is not available in this scenario", name)
	}
	return f.executor.CallTool(ctx, name, arguments)
}
