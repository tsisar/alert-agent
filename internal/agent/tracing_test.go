package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/alert-agent/internal/telemetry"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestInvestigationOTLP(t *testing.T) {
	for _, capture := range []bool{false, true} {
		t.Run(map[bool]string{false: "metadata", true: "content"}[capture], func(t *testing.T) {
			body := exportInvestigation(t, capture)
			var request collector.ExportTraceServiceRequest
			if err := proto.Unmarshal(body, &request); err != nil {
				t.Fatal(err)
			}
			if len(request.ResourceSpans) != 1 || len(request.ResourceSpans[0].ScopeSpans) != 1 {
				t.Fatalf("bad OTLP envelope")
			}
			spans := request.ResourceSpans[0].ScopeSpans[0].Spans
			if len(spans) != 5 {
				t.Fatalf("received %d spans", len(spans))
			}
			var rootID []byte
			var session string
			operations := map[string]int{}
			var input, output int64
			for _, sp := range spans {
				attr := map[string]string{}
				for _, kv := range sp.Attributes {
					attr[kv.Key] = kv.Value.GetStringValue()
					switch kv.Key {
					case "gen_ai.usage.input_tokens":
						input += kv.Value.GetIntValue()
					case "gen_ai.usage.output_tokens":
						output += kv.Value.GetIntValue()
					}
				}
				if session == "" {
					session = attr["gen_ai.conversation.id"]
				}
				if session == "" || attr["gen_ai.conversation.id"] != session || attr["gen_ai.agent.name"] != "alert-agent" || !bytes.Equal(sp.TraceId, spans[0].TraceId) {
					t.Fatal("broken session")
				}
				op := attr["gen_ai.operation.name"]
				operations[op]++
				switch op {
				case "invoke_agent":
					rootID = sp.SpanId
					if len(sp.ParentSpanId) > 0 || attr["alert_agent.outcome"] != "ok" || attr["alert_agent.summary"] != "rendered" || attr["alert_agent.diagnosis"] != "observations_only" || attr["alert_agent.rejection_reason"] != "invalid_report" || len(sp.Events) != 1 {
						t.Fatal("missing quality signals")
					}
					if capture && (!strings.Contains(attr["gen_ai.output.messages"], "count=12") || !strings.Contains(attr["gen_ai.input.messages"], "private-alert")) {
						t.Fatal("missing accepted turn")
					}
				case "chat":
					if attr["gen_ai.request.model"] != "test-model" || attr["gen_ai.output.messages"] != "" {
						t.Fatal("unexpected model data")
					}
				case "execute_tool":
					if attr["gen_ai.tool.name"] != "query_prometheus" || attr["alert_agent.evidence"] != "recorded" || attr["gen_ai.tool.call.id"] != "t" {
						t.Fatal("missing tool evidence")
					}
					if capture && (!json.Valid([]byte(attr["gen_ai.tool.call.arguments"])) || !strings.Contains(attr["gen_ai.tool.call.result"], "private-record")) {
						t.Fatal("missing tool payload")
					}
				}
			}
			if operations["invoke_agent"] != 1 || operations["chat"] != 3 || operations["execute_tool"] != 1 || input != 123 || output != 19 {
				t.Fatalf("ops=%v tokens=%d/%d", operations, input, output)
			}
			for _, sp := range spans {
				if !bytes.Equal(sp.SpanId, rootID) && !bytes.Equal(sp.ParentSpanId, rootID) {
					t.Fatal("detached child")
				}
			}
			if bytes.Contains(body, []byte("rejected-draft")) || bytes.Contains(body, []byte("test-token")) {
				t.Fatal("leaked rejected output or bearer token")
			}
			if !capture && (bytes.Contains(body, []byte("private-")) || bytes.Contains(body, []byte("count=12"))) {
				t.Fatal("content in metadata mode")
			}
		})
	}
}

// Send one synthetic investigation through the actual batch exporter.
func exportInvestigation(t *testing.T, capture bool) []byte {
	t.Helper()
	bodies := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/traces" || r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Error("incorrect OTLP transport or authorization")
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		select {
		case bodies <- b:
		default:
			t.Error("unexpected extra batch")
		}
	}))
	defer server.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer%20test-token")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "none")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", "none")
	t.Setenv("OTEL_BSP_MAX_EXPORT_BATCH_SIZE", "512")
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "5000")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "ego.tenant=testing")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tp, err := telemetry.NewProvider(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first := requestTool()
	first.PromptTokens, first.CompletionTokens = 123, 19
	first.ToolCalls[0].Arguments = `{"query":"private-query"}`
	p := &mockProvider{responses: []*llm.ChatResponse{first, answer("rejected-draft 97"), answer(`{"findings":[{"id":"a","value_ref":"s1#/count"}]}`)}}
	ex := &imageTestExecutor{run: func(int, string, json.RawMessage) (*llm.ToolResult, error) {
		return &llm.ToolResult{Content: `{"name":"private-record","count":12}`}, nil
	}}
	cfg := testLLMConfig()
	cfg.Model = "test-model"
	payload := testPayload()
	payload.Message = "private-alert"
	ag := New(p, ex, cfg, testPrompts()).WithTracing(tp, capture)
	_, runErr := ag.Run(ctx, payload, testScenario())
	if err := tp.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatal(runErr)
	}
	select {
	case b := <-bodies:
		return b
	case <-ctx.Done():
		t.Fatal("no export received")
		return nil
	}
}

func TestTraceFailuresHideErrorDetails(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() {
		if err := tp.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	ex := &imageTestExecutor{run: func(int, string, json.RawMessage) (*llm.ToolResult, error) { return nil, errors.New("private-error") }}
	p := &mockProvider{responses: []*llm.ChatResponse{requestTool(), answer("private-draft"), answer("private-draft")}}
	ag := New(p, ex, testLLMConfig(), testPrompts()).WithTracing(tp, true)
	_, err := ag.Run(context.Background(), testPayload(), testScenario())
	if !errors.Is(err, ErrNoEvidence) {
		t.Fatal(err)
	}
	failed := 0
	for _, sp := range rec.Ended() {
		if sp.Status().Code == codes.Error {
			failed++
		}
		if strings.Contains(sp.Status().Description, "private-") {
			t.Fatal("error leak")
		}
		for _, kv := range sp.Attributes() {
			if kv.Key == "gen_ai.output.messages" || strings.Contains(kv.Value.AsString(), "private-") {
				t.Fatal("content leak")
			}
		}
	}
	if failed != 2 {
		t.Fatalf("got %d failed spans", failed)
	}
}

func TestTraceOversizedContent(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	agent := New(nil, nil, testLLMConfig(), testPrompts()).WithTracing(tp, true)
	ctx, span := agent.startSpan(context.Background(), "invoke_agent", "test")
	agent.message(span, "gen_ai.input.messages", "user", strings.Repeat("a", maxTraceContent+1))
	span.End()
	if err := tp.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	cut := false
	for _, kv := range rec.Ended()[0].Attributes() {
		if kv.Key == "gen_ai.input.messages" {
			t.Fatal("oversized input must be omitted")
		}
		if kv.Key == "ego.input.truncated" {
			cut = kv.Value.AsBool()
		}
	}
	if !cut {
		t.Fatal("Ego must know the trace is incomplete")
	}
}
