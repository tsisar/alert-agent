package storage

import (
	"crypto/sha256"
	_ "embed"
	"fmt"

	"gopkg.in/yaml.v3"
	"gorm.io/gorm"
)

//go:embed seed/scenarios.yaml
var seedScenariosYAML []byte

//go:embed seed/prompts.yaml
var seedPromptsYAML []byte

type seedScenario struct {
	Name     string            `yaml:"name"`
	Match    map[string]string `yaml:"match"`
	Prompt   string            `yaml:"prompt"`
	Tools    []string          `yaml:"tools"`
	Channels struct {
		Telegram string `yaml:"telegram"`
		Slack    string `yaml:"slack"`
	} `yaml:"channels"`
	Timeout    string `yaml:"timeout"`
	Priority   string `yaml:"priority"`
	SendImages bool   `yaml:"send_images"`
}

type seedScenariosFile struct {
	Scenarios []seedScenario `yaml:"scenarios"`
}

type seedPromptsFile struct {
	System   string `yaml:"system"`
	Summary  string `yaml:"summary"`
	Resolved string `yaml:"resolved"`
	Paused   string `yaml:"paused"`
}

// Seed populates the database with default scenarios and prompts
// on first use and upgrades the original unmodified summary prompt.
func Seed(db *gorm.DB) error {
	if err := seedScenarios(db); err != nil {
		return fmt.Errorf("seed scenarios: %w", err)
	}
	if err := seedPrompts(db); err != nil {
		return fmt.Errorf("seed prompts: %w", err)
	}
	return nil
}

func seedScenarios(db *gorm.DB) error {
	var count int64
	if err := db.Model(&Scenario{}).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	var file seedScenariosFile
	if err := yaml.Unmarshal(seedScenariosYAML, &file); err != nil {
		return fmt.Errorf("parse seed scenarios: %w", err)
	}

	for i, s := range file.Scenarios {
		timeout := s.Timeout
		if timeout == "" {
			timeout = "2m"
		}
		priority := s.Priority
		if priority == "" {
			priority = "normal"
		}

		model := Scenario{
			Name:            s.Name,
			OrderIndex:      i * 10,
			Match:           JSONMap(s.Match),
			Prompt:          s.Prompt,
			Tools:           JSONStringSlice(s.Tools),
			ChannelTelegram: s.Channels.Telegram,
			ChannelSlack:    s.Channels.Slack,
			Timeout:         timeout,
			Priority:        priority,
			SendImages:      s.SendImages,
		}
		if err := db.Create(&model).Error; err != nil {
			return fmt.Errorf("create scenario %q: %w", s.Name, err)
		}
	}
	return nil
}

// Exact hashes of stock summaries containing example measurements.
const legacyEmojiSummaryHash = "7ab34238ce742250929a248b3f956a226c081a23ffc4b446ab2b65450a5037ee"
const originalSummaryHash = "2748a7dde58e8f177dcbf7f4c5817910d69bda53c4026189e7816c962b9b1fed"

func seedPrompts(db *gorm.DB) error {
	var file seedPromptsFile
	if err := yaml.Unmarshal(seedPromptsYAML, &file); err != nil {
		return fmt.Errorf("parse seed prompts: %w", err)
	}

	prompts := []Prompt{
		{Key: "system", Value: file.System},
		{Key: "summary", Value: file.Summary},
		{Key: "resolved", Value: file.Resolved},
		{Key: "paused", Value: file.Paused},
	}
	for _, p := range prompts {
		var stored Prompt
		if err := db.Where(Prompt{Key: p.Key}).Attrs(p).FirstOrCreate(&stored).Error; err != nil {
			return fmt.Errorf("seed prompt %q: %w", p.Key, err)
		}
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(stored.Value)))
		if stored.Key == "summary" && (hash == originalSummaryHash || hash == legacyEmojiSummaryHash) {
			// Compare again on write in case an operator just edited it.
			if err := db.Model(&stored).Where("value = ?", stored.Value).Update("value", p.Value).Error; err != nil {
				return err
			}
		}
	}
	return nil
}
