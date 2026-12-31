package replay

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tsisar/alert-agent/internal/agent"
	"github.com/tsisar/alert-agent/internal/config"
	"github.com/tsisar/alert-agent/internal/scenario"
)

var testCfg = config.Config{Investigation: config.DefaultInvestigation(), LLM: config.LLMConfig{Model: "test", MaxTokens: 4096, APIKey: "do-not-record"}}

func example(t *testing.T, name string) Case {
	t.Helper()
	c, err := Load("../../test/replay/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRegressionCases(t *testing.T) {
	files, err := filepath.Glob("../../test/replay/*.json")
	if err != nil || len(files) == 0 {
		t.Fatal("missing regression cases")
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			c, err := Load(file)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				got := Run(t.Context(), c, testCfg, nil, false)
				if got.Status != "pass" || got.Misses != 0 || got.Turns != len(c.Turns) || got.Tokens == 0 || got.Report != "" || got.Summary != "" {
					t.Fatalf("%+v", got)
				}
			}
		})
	}
}

func TestScopedRecoverySignals(t *testing.T) {
	c := example(t, "scoped-series-recovery")
	score := Run(t.Context(), c, testCfg, nil, false)
	if score.Status != "pass" || score.ScopeRejections != 1 || !score.CollectionRetry || !score.ReportRetry || score.ToolCalls != 3 || score.Misses != 0 {
		t.Fatalf("%+v", score)
	}
}

func TestReplayLocalEvidenceRead(t *testing.T) {
	c := example(t, "cross-row-correction")
	c.Calls[0].Content = strings.TrimSuffix(c.Calls[0].Content, "]") + strings.Repeat(",123", 4000) + "]"
	read := c.Turns[1]
	read.ToolCalls[0].Name = "read_evidence"
	read.ToolCalls[0].Arguments = `{"source":"s1","contains":"/0/"}`
	got := Run(t.Context(), c, testCfg, nil, false)
	if got.Status != "pass" || got.Misses != 0 || got.Previews != 1 || got.Reads != 1 || got.BytesRemoved <= 0 || got.ToolCalls != 2 || got.Correction {
		t.Fatalf("%+v", got)
	}
	c.Tools[0].Name = "read_evidence"
	c.Calls[0].Tool = "read_evidence"
	if c.validate() == nil {
		t.Fatal("accepted a local tool as an MCP recording")
	}
}

func TestWrongSelectionIsNotAQualityPass(t *testing.T) {
	c := example(t, "cross-row-correction")
	// The worker observation is real and valid, but irrelevant to this question.
	last := &c.Turns[2].ToolCalls[0]
	last.Arguments = strings.ReplaceAll(last.Arguments, "/0/", "/1/")
	got := Run(t.Context(), c, testCfg, nil, true)
	if got.Outcome != "ok" || got.Status != "fail" || !slices.Equal(got.Failures, []string{"findings", "summary", "forbidden_text"}) || !got.Correction || got.Rejection != "evidence_mismatch" {
		t.Fatalf("%+v", got)
	}
}

func TestRecordingMissCannotPassAsEmptyEvidence(t *testing.T) {
	c := example(t, "empty-source")
	c.Calls[0].Arguments = json.RawMessage(`{"query":"other"}`)
	got := Run(t.Context(), c, testCfg, nil, false)
	if got.Outcome != "no_evidence" || got.Status != "fail" || got.Misses != 1 || !slices.Contains(got.Failures, "unused_recording") {
		t.Fatalf("%+v", got)
	}
	c = example(t, "empty-source")
	c.Turns[0].ToolCalls[0].Name = "unknown"
	got = Run(t.Context(), c, testCfg, nil, false)
	if got.Misses != 1 || got.Status != "fail" {
		t.Fatalf("%+v", got)
	}
}

func TestReplayMatchesArgumentsAndOrder(t *testing.T) {
	args := json.RawMessage(`{"id":9007199254740993,"b":1}`)
	c := Case{Calls: []Call{{Tool: "read", Arguments: args, Content: "first"}, {Tool: "read", Arguments: args, Content: "second"}, {Tool: "other", Arguments: args, Error: "timeout"}}}
	p := newPlayback(c)
	if _, err := p.CallTool(t.Context(), "read", json.RawMessage(`{"b":1,"id":9007199254740992}`)); err == nil {
		t.Fatal("large integer collision")
	}
	if _, err := p.CallTool(t.Context(), "other", args); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	for _, want := range []string{"first", "second"} {
		got, err := p.CallTool(t.Context(), "read", json.RawMessage(`{"b":1, "id":9007199254740993}`))
		if err != nil || got.Content != want {
			t.Fatalf("got %v err %v", got, err)
		}
	}
	if _, err := p.CallTool(t.Context(), "read", args); err == nil || p.misses != 2 {
		t.Fatal("response reused")
	}
}

func TestPrivateRecordingRoundTrip(t *testing.T) {
	c := example(t, "cross-row-correction")
	path := filepath.Join(t.TempDir(), "private.json")
	recorder, err := NewRecorder(path)
	if err != nil {
		t.Fatal(err)
	}
	sc := &scenario.Scenario{Name: c.Name, Prompt: c.Prompt, Timeout: scenario.Duration{Duration: time.Minute}, Channels: scenario.Channels{Telegram: "private-destination"}}
	for range 2 {
		mock := newPlayback(c)
		ag := agent.New(mock, mock, testCfg.LLM, prompts(c.System)).Quiet().WithRecorder(recorder)
		if _, err := ag.Run(t.Context(), &c.Alert, sc); err != nil {
			t.Fatal(err)
		}
		c.Alert.Message = "second-run"
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("file permissions %v err %v", info, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"second-run", "do-not-record", "private-destination"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("leaked %s", secret)
		}
	}
	if _, err := NewRecorder(path); err == nil {
		t.Fatal("existing path accepted")
	}
	captured, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if captured.AsOf.IsZero() {
		t.Fatal("missing measurement reference time")
	}
	got := Run(t.Context(), captured, testCfg, nil, false)
	if got.Status != "unscored" || got.Outcome != "ok" {
		t.Fatalf("unreviewed recording: %+v", got)
	}
	captured.Expect = c.Expect
	got = Run(t.Context(), captured, testCfg, nil, true)
	if got.Status != "pass" || got.Summary != c.Expect.Summary || got.Report == "" {
		t.Fatalf("recording did not replay: %+v", got)
	}
}

func TestMalformedCases(t *testing.T) {
	c := example(t, "ordered-ratio")
	data, _ := json.Marshal(c)
	for _, bad := range []string{string(data) + "{}", strings.Replace(string(data), `"timeout":`, `"timeout_typo":`, 1), strings.Replace(string(data), `"outcome":"ok"`, `"outcome":"error"`, 1)} {
		p := filepath.Join(t.TempDir(), "case.json")
		if err := os.WriteFile(p, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatal("bad fixture accepted")
		}
	}
}

func TestDiagnosisChangesReplayScore(t *testing.T) {
	c := example(t, "conflicting-sample")
	score := Run(t.Context(), c, testCfg, nil, false)
	if score.Status != "pass" || score.Diagnosis != "conflicting" || score.Conflicts != 1 || score.Report != "" {
		t.Fatalf("%+v", score)
	}
	c.Expect.Diagnosis = "source_reported"
	score = Run(t.Context(), c, testCfg, nil, false)
	if score.Status != "fail" || !slices.Equal(score.Failures, []string{"diagnosis"}) {
		t.Fatalf("%+v", score)
	}
	c.Expect.Diagnosis = "confirmed"
	if c.validate() == nil {
		t.Fatal("accepted an unsupported diagnosis")
	}
}

func TestReviewSignals(t *testing.T) {
	for _, tc := range []struct{ name, reason, outcome string }{
		{"unsupported-cause", "missing", "finished"},
		{"conflicting-sample", "conflict", "finished"},
		{"review-alternative", "single_query", "revised"},
		{"source-attribution", "", ""},
	} {
		got := Run(t.Context(), example(t, tc.name), testCfg, nil, false)
		if got.Status != "pass" || got.ReviewReason != tc.reason || got.ReviewOutcome != tc.outcome {
			t.Fatalf("%s: %+v", tc.name, got)
		}
	}
}

func TestReplayUsesRecordedTimeForFreshness(t *testing.T) {
	c := example(t, "freshness-review")
	got := Run(t.Context(), c, testCfg, nil, true)
	if got.Status != "pass" || got.ReviewReason != "freshness" || got.ReviewOutcome != "revised" || got.Freshness.BeforeAlert != 1 || got.Freshness.Recent != 1 || strings.Contains(got.Summary, "97") {
		t.Fatalf("%+v", got)
	}
	c.AsOf = c.AsOf.Add(time.Hour)
	got = Run(t.Context(), c, testCfg, nil, true)
	if got.Status != "fail" || got.Freshness.Historical != 1 || got.Freshness.BeforeAlert != 1 || got.Freshness.Recent != 0 || got.Diagnosis != "insufficient" {
		t.Fatalf("%+v", got)
	}
}

func TestReplayBriefing(t *testing.T) {
	c := example(t, "disk-stale-webhook")
	c.Briefing = true
	c.Expect = nil
	note := c.Turns[1]
	note.Content = `{"summary":"Grafana flagged high disk usage on the data volume.","assessment":"If this persists, writes could fail.","next_check":"How does disk usage compare to the last healthy sample?","support":[1]}`
	bad := note
	bad.Content = strings.Replace(note.Content, "high disk usage", "90% disk usage", 1)
	c.Turns = append(c.Turns, bad, note)
	got := Run(t.Context(), c, testCfg, nil, true)
	if got.Briefing != "accepted" || got.BriefingAttempts != 2 || got.Misses != 0 || got.Turns != len(c.Turns) || !strings.Contains(got.Summary, "data volume") || !strings.Contains(got.Report, "81.25%") || strings.Contains(got.Report, "s1#") || strings.Contains(got.Summary, "84.04") {
		t.Fatalf("%+v", got)
	}
}

func TestBriefingPreservesConflictWithoutPointers(t *testing.T) {
	c := example(t, "conflicting-sample")
	c.Briefing = true
	c.Expect = nil
	got := Run(t.Context(), c, testCfg, nil, true)
	if got.Misses != 0 || got.Turns != len(c.Turns) || !strings.Contains(got.Summary, "conflict") || !strings.Contains(got.Report, "another reading") || strings.Contains(got.Report, "#/") {
		t.Fatalf("%+v", got)
	}
}
