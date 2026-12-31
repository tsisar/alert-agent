package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tsisar/alert-agent/internal/config"
)

func TestReplayMatrix(t *testing.T) {
	old := cfg
	t.Cleanup(func() { cfg = old })
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var request struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		b, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(b, &request) != nil || len(request.Messages) < 2 {
			t.Error("bad request")
			w.WriteHeader(400)
			return
		}
		if bytes.Contains(b, []byte("Stock is 97")) || bytes.Contains(b, []byte("Inventory — stock=12")) {
			t.Error("leaked recorded draft or expectation")
		}
		w.Header().Set("Content-Type", "application/json")
		if len(request.Messages) == 2 {
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"x","type":"function","function":{"name":"monitor__read","arguments":"{\"query\":\"inventory\"}"}}]}}]}`)
			return
		}
		if !bytes.Contains(b, []byte("Evidence s1")) {
			t.Error("missing recorded tool response")
		}
		answer := `{"findings":[{"id":"a","value_ref":"s1#/stock"}]}`
		if request.Model == "candidate" && strings.HasPrefix(request.Messages[0].Content, "second") {
			answer = "unsupported answer"
		}
		_, _ = fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}]}`, answer)
	}))
	defer srv.Close()
	cfg = config.Config{LLM: config.LLMConfig{APIKey: "local-test", BaseURL: srv.URL, Model: "baseline"}, Investigation: config.DefaultInvestigation()}
	file := "../../../test/replay/reject-invented.json"
	run := func(args ...string) ([]comparison, error) {
		cmd := newReplayCmd()
		cmd.SetArgs(append(args, file))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		err := cmd.Execute()
		var items []comparison
		if out.Len() > 0 {
			if err := json.Unmarshal(out.Bytes(), &items); err != nil {
				t.Fatalf("bad JSON: %v", err)
			}
		}
		return items, err
	}
	if items, err := run(); err != nil || len(items) != 1 || items[0].Passed != 1 || requests.Load() != 0 {
		t.Fatalf("offline: %v %v", items, err)
	}
	if _, err := run("--model", "candidate"); err == nil || requests.Load() != 0 {
		t.Fatal("live mode must be explicit")
	}
	dir := t.TempDir()
	args := []string{"--live", "--model", "baseline", "--model", "candidate"}
	for _, system := range []string{"first", "second"} {
		path := filepath.Join(dir, system)
		if err := os.WriteFile(path, []byte(system), 0600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--system", path)
	}
	results, err := run(args...)
	if err == nil || len(results) != 5 || requests.Load() != 12 {
		t.Fatalf("runs=%+v requests=%d error=%v", results, requests.Load(), err)
	}
	if got := results[4].Scores[0].ReportAttempts; got != 5 {
		t.Fatalf("candidate attempts = %d", got)
	}
	for i, result := range results {
		if (i == 4 && result.Failed != 1) || (i != 4 && result.Passed != 1) || result.Scores[0].Report != "" {
			t.Fatalf("unexpected comparison %d: %+v", i, result)
		}
	}
}
