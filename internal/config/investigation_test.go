package config

import (
	"os"
	"testing"
	"time"
)

func TestInvestigationConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, key := range []string{"INVESTIGATION_MAX_REPORT_ATTEMPTS", "INVESTIGATION_MAX_SAMPLE_AGE", "INVESTIGATION_REVIEW_ENABLED", "INVESTIGATION_MAX_TOOL_RESULT_BYTES", "INVESTIGATION_MAX_TOKENS", "INVESTIGATION_MAX_TOOL_CALLS", "INVESTIGATION_MAX_UNCHANGED_CALLS", "INVESTIGATION_TOOL_TIMEOUT"} {
		t.Setenv(key, "")
	}
	cfg, err := Load("")
	if err != nil || cfg.Investigation != DefaultInvestigation() || cfg.Investigation.MaxReportAttempts != 5 {
		t.Fatalf("defaults: %+v err=%v", cfg.Investigation, err)
	}
	if err := os.WriteFile("test.yaml", []byte("investigation:\n  max_report_attempts: 3\n  tool_timeout: 12s\n  max_tokens: 12345\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INVESTIGATION_MAX_SAMPLE_AGE", "12m")
	t.Setenv("INVESTIGATION_REVIEW_ENABLED", "false")
	t.Setenv("INVESTIGATION_MAX_TOOL_CALLS", "11")
	t.Setenv("INVESTIGATION_MAX_TOOL_RESULT_BYTES", "8192")
	t.Setenv("INVESTIGATION_MAX_UNCHANGED_CALLS", "3")
	cfg, err = Load("test.yaml")
	if err != nil || cfg.Investigation != (InvestigationConfig{MaxReportAttempts: 3, MaxSampleAge: 12 * time.Minute, MaxTokens: 12345, MaxToolCalls: 11, MaxToolResultBytes: 8192, MaxUnchangedCalls: 3, ToolTimeout: 12 * time.Second}) {
		t.Fatalf("overrides: %+v err=%v", cfg.Investigation, err)
	}
	t.Setenv("INVESTIGATION_MAX_REPORT_ATTEMPTS", "1")
	t.Setenv("INVESTIGATION_TOOL_TIMEOUT", "250ms")
	t.Setenv("INVESTIGATION_MAX_TOKENS", "987")
	cfg, err = Load("test.yaml")
	if err != nil || cfg.Investigation.MaxReportAttempts != 1 || cfg.Investigation.ToolTimeout != 250*time.Millisecond || cfg.Investigation.MaxTokens != 987 {
		t.Fatalf("env overrides: %+v err=%v", cfg.Investigation, err)
	}
	for key, value := range map[string]string{"INVESTIGATION_MAX_REPORT_ATTEMPTS": "0", "INVESTIGATION_MAX_SAMPLE_AGE": "0s", "INVESTIGATION_MAX_TOOL_RESULT_BYTES": "2047", "INVESTIGATION_MAX_TOOL_CALLS": "0", "INVESTIGATION_MAX_TOKENS": "-1", "INVESTIGATION_MAX_UNCHANGED_CALLS": "1", "INVESTIGATION_TOOL_TIMEOUT": "0s"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			if _, err := Load(""); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}
