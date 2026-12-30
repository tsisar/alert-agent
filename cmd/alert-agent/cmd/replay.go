package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tsisar/alert-agent/internal/llm"
	"github.com/tsisar/alert-agent/internal/replay"
)

type comparison struct {
	Mode        string         `json:"mode"`
	Model       string         `json:"model"`
	Prompt      string         `json:"prompt"`
	Passed      int            `json:"passed"`
	Failed      int            `json:"failed"`
	Unscored    int            `json:"unscored"`
	Tokens      int            `json:"tokens"`
	Corrections int            `json:"corrections"`
	Scores      []replay.Score `json:"scores"`
}

func newReplayCmd() *cobra.Command {
	var live, show bool
	var models, systems []string
	cmd := &cobra.Command{
		Use: "replay CASE.json [CASE.json ...]", Short: "Check recorded investigations offline or compare models using local tool results",
		Args: cobra.MinimumNArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !live && (len(models) > 0 || len(systems) > 0) {
				return errors.New("model and system overrides require --live")
			}
			if live && len(models) == 0 {
				models = []string{cfg.LLM.Model}
			}
			for _, name := range models {
				if strings.TrimSpace(name) == "" {
					return errors.New("empty model name")
				}
			}
			// Validate all inputs before sending anything to the model endpoint.
			var cases []replay.Case
			for _, file := range args {
				c, err := replay.Load(file)
				if err != nil {
					return fmt.Errorf("%s: %w", file, err)
				}
				if live && c.Expect == nil {
					return errors.New("review and label all recordings before live comparison")
				}
				cases = append(cases, c)
			}
			prompts := map[string]string{}
			for _, file := range systems {
				b, err := os.ReadFile(file)
				if err != nil {
					return err
				}
				if strings.TrimSpace(string(b)) == "" {
					return errors.New("empty system prompt")
				}
				prompts[file] = string(b)
			}
			if len(systems) == 0 {
				systems = []string{""}
			}
			var results []comparison
			failed := false
			run := func(mode, modelName, file string, p llm.Provider) {
				item := comparison{Mode: mode, Model: modelName, Prompt: file}
				if file == "" {
					item.Prompt = "recorded"
				}
				runCfg := cfg
				for _, c := range cases {
					if file != "" {
						c.System = prompts[file]
					}
					runCfg.LLM.Model = modelName
					if p == nil {
						runCfg.LLM.Model = c.Model
					}
					score := replay.Run(cmd.Context(), c, runCfg, p, show)
					item.Scores = append(item.Scores, score)
					item.Tokens += score.Tokens
					if score.Correction {
						item.Corrections++
					}
					switch score.Status {
					case "pass":
						item.Passed++
					case "unscored":
						item.Unscored++
						failed = true
					default:
						item.Failed++
						failed = true
					}
				}
				results = append(results, item)
			}
			run("offline", "recorded", "", nil)
			for _, name := range models {
				provider, err := newProvider(name, true)
				if err != nil {
					return err
				}
				for _, file := range systems {
					run("live", name, file, provider)
				}
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			if err := enc.Encode(results); err != nil {
				return err
			}
			if failed {
				return errors.New("replay contains failed or unscored cases")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&live, "live", false, "Also send alerts, prompts and replayed data to the configured LLM endpoint")
	cmd.Flags().StringArrayVar(&models, "model", nil, "Model to evaluate with --live (repeatable)")
	cmd.Flags().StringArrayVar(&systems, "system", nil, "Replacement system prompt file with --live (repeatable)")
	cmd.Flags().BoolVar(&show, "show", false, "Include potentially sensitive rendered reports and summaries")
	return cmd
}

func init() { rootCmd.AddCommand(newReplayCmd()) }
