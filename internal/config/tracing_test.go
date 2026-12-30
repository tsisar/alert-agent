package config

import "testing"

func TestTracingOptIn(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, k := range []string{"TRACING_ENABLED", "TRACING_CAPTURE_CONTENT", "ALERT_AGENT_TRACING_ENABLED", "ALERT_AGENT_TRACE_CONTENT"} {
		t.Setenv(k, "")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://localhost:4318")
	cfg, err := Load("")
	if err != nil || cfg.Tracing.Enabled || cfg.Tracing.CaptureContent {
		t.Fatalf("default: %+v, %v", cfg.Tracing, err)
	}
	t.Setenv("ALERT_AGENT_TRACING_ENABLED", "true")
	cfg, err = Load("")
	if err != nil || !cfg.Tracing.Enabled || cfg.Tracing.CaptureContent {
		t.Fatalf("metadata: %+v, %v", cfg.Tracing, err)
	}
	t.Setenv("ALERT_AGENT_TRACE_CONTENT", "true")
	cfg, err = Load("")
	if err != nil || !cfg.Tracing.Enabled || !cfg.Tracing.CaptureContent {
		t.Fatalf("content: %+v, %v", cfg.Tracing, err)
	}
}
