package main

import (
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	pluginID      = "smart-auto-router"
	pluginName    = "Smart Auto Router"
	pluginVersion = "1.1.0"
	pluginRepo    = "https://github.com/girayk/cpa-plugin-smart-auto-router"

	defaultCooldownSeconds   = 180
	defaultCooldownThreshold = 2
	maxCooldownSeconds       = 900
)

type virtualModelSpec struct {
	ID                  string `yaml:"id" json:"id"`
	Description         string `yaml:"description" json:"description"`
	MinTier             string `yaml:"min_tier" json:"min_tier"`
	ForceReview         bool   `yaml:"force_review" json:"force_review"`
	ContextLength       int64  `yaml:"context_length" json:"context_length"`
	MaxCompletionTokens int64  `yaml:"max_completion_tokens" json:"max_completion_tokens"`
}

type familyModels struct {
	Low    string `yaml:"low" json:"low"`
	Medium string `yaml:"medium" json:"medium"`
	High   string `yaml:"high" json:"high"`
	XHigh  string `yaml:"xhigh" json:"xhigh"`
	Review string `yaml:"review,omitempty" json:"review,omitempty"`
}

type triageConfig struct {
	Enabled        bool     `yaml:"enabled" json:"enabled"`
	Models         []string `yaml:"models" json:"models"`
	MinConfidence  float64  `yaml:"min_confidence" json:"min_confidence"`
	TimeoutSeconds int      `yaml:"timeout_seconds" json:"timeout_seconds"`
}

type thresholdConfig struct {
	WarmCacheMinTokens int `yaml:"warm_cache_min_tokens" json:"warm_cache_min_tokens"`
	MegaContextTokens  int `yaml:"mega_context_tokens" json:"mega_context_tokens"`
}

type rolesConfig struct {
	DefaultFamily             string `yaml:"default_family" json:"default_family"`
	MegaContextModel          string `yaml:"mega_context_model" json:"mega_context_model"`
	MegaContextMaxModel       string `yaml:"mega_context_max_model" json:"mega_context_max_model"`
	StuckEscalationFromClaude string `yaml:"stuck_escalation_from_claude" json:"stuck_escalation_from_claude"`
	StuckEscalationFromGemini string `yaml:"stuck_escalation_from_gemini" json:"stuck_escalation_from_gemini"`
	ReviewWhenLastClaude      string `yaml:"review_when_last_claude" json:"review_when_last_claude"`
	ReviewWhenLastGemini      string `yaml:"review_when_last_gemini" json:"review_when_last_gemini"`
	ReviewWhenLastCodex       string `yaml:"review_when_last_codex" json:"review_when_last_codex"`
	CodexReviewModel          string `yaml:"codex_review_model" json:"codex_review_model"`
}

type routerConfig struct {
	Enabled           bool                    `yaml:"enabled" json:"enabled"`
	LogPath           string                  `yaml:"log_path" json:"log_path"`
	CooldownSeconds   int                     `yaml:"cooldown_seconds" json:"cooldown_seconds"`
	CooldownThreshold int                     `yaml:"cooldown_threshold" json:"cooldown_threshold"`
	VirtualModels     []virtualModelSpec      `yaml:"virtual_models" json:"virtual_models"`
	Triage            triageConfig            `yaml:"triage" json:"triage"`
	Thresholds        thresholdConfig         `yaml:"thresholds" json:"thresholds"`
	Families          map[string]familyModels `yaml:"families" json:"families"`
	Roles             rolesConfig             `yaml:"roles" json:"roles"`
	Fallbacks         map[string][]string     `yaml:"fallbacks,omitempty" json:"fallbacks,omitempty"`
}

func defaultRouterConfig() routerConfig {
	home, _ := os.UserHomeDir()
	logPath := ""
	if home != "" {
		logPath = filepath.Join(home, ".cli-proxy-api", "smart-auto-router-decisions.jsonl")
	}
	return routerConfig{
		Enabled:           true,
		LogPath:           logPath,
		CooldownSeconds:   defaultCooldownSeconds,
		CooldownThreshold: defaultCooldownThreshold,
		VirtualModels: []virtualModelSpec{
			{
				ID:                  "smart-auto",
				Description:         "Quality-first smart router with automatic tier selection, cache-aware stickiness, and cross-family review",
				MinTier:             "low",
				ContextLength:       400000,
				MaxCompletionTokens: 65536,
			},
			{
				ID:                  "auto",
				Description:         "Smart quality-first router alias",
				MinTier:             "low",
				ContextLength:       400000,
				MaxCompletionTokens: 65536,
			},
			{
				ID:                  "auto-max",
				Description:         "Maximum quality tier (High/XHigh reasoning floor)",
				MinTier:             "high",
				ContextLength:       400000,
				MaxCompletionTokens: 65536,
			},
			{
				ID:                  "auto-review",
				Description:         "Dedicated cross-family adversarial code and plan reviewer",
				MinTier:             "high",
				ForceReview:         true,
				ContextLength:       400000,
				MaxCompletionTokens: 32768,
			},
		},
		// Leave triage models, families, and role overrides empty by default so fresh installs
		// automatically discover the best models from the user's own live CLIProxyAPI catalog.
		Triage: triageConfig{
			Enabled:        true,
			Models:         []string{},
			MinConfidence:  0.72,
			TimeoutSeconds: 5,
		},
		Thresholds: thresholdConfig{
			WarmCacheMinTokens: 12000,
			MegaContextTokens:  130000,
		},
		Families:  map[string]familyModels{},
		Roles:     rolesConfig{DefaultFamily: ""},
		Fallbacks: map[string][]string{},
	}
}

func decodeRouterConfig(rawYAML []byte) (routerConfig, error) {
	cfg := defaultRouterConfig()
	if len(strings.TrimSpace(string(rawYAML))) == 0 {
		return cfg, nil
	}
	if err := yaml.Unmarshal(rawYAML, &cfg); err != nil {
		return routerConfig{}, err
	}
	if len(cfg.VirtualModels) == 0 {
		cfg.VirtualModels = defaultRouterConfig().VirtualModels
	}
	for i := range cfg.VirtualModels {
		if cfg.VirtualModels[i].ContextLength <= 0 {
			cfg.VirtualModels[i].ContextLength = 400000
		}
		if cfg.VirtualModels[i].MaxCompletionTokens <= 0 {
			cfg.VirtualModels[i].MaxCompletionTokens = 65536
		}
	}
	if cfg.Thresholds.WarmCacheMinTokens <= 0 {
		cfg.Thresholds.WarmCacheMinTokens = 12000
	}
	if cfg.Thresholds.MegaContextTokens <= 0 {
		cfg.Thresholds.MegaContextTokens = 130000
	}
	if cfg.Triage.MinConfidence <= 0 {
		cfg.Triage.MinConfidence = 0.72
	}
	if cfg.CooldownSeconds < 0 {
		cfg.CooldownSeconds = 0
	}
	if cfg.CooldownThreshold <= 0 {
		cfg.CooldownThreshold = defaultCooldownThreshold
	}
	if cfg.Families == nil {
		cfg.Families = map[string]familyModels{}
	}
	if cfg.Fallbacks == nil {
		cfg.Fallbacks = map[string][]string{}
	}
	return cfg, nil
}

func (c routerConfig) matchVirtualModel(requested string) (virtualModelSpec, bool) {
	req := strings.ToLower(strings.TrimSpace(requested))
	for _, vm := range c.VirtualModels {
		if strings.ToLower(strings.TrimSpace(vm.ID)) == req {
			return vm, true
		}
	}
	return virtualModelSpec{}, false
}

func (c routerConfig) familyModel(family, tier string) string {
	fm, ok := c.Families[family]
	if !ok {
		fm = c.Families[c.Roles.DefaultFamily]
	}
	switch tier {
	case "low":
		if fm.Low != "" {
			return fm.Low
		}
	case "medium":
		if fm.Medium != "" {
			return fm.Medium
		}
	case "xhigh":
		if fm.XHigh != "" {
			return fm.XHigh
		}
	}
	if fm.High != "" {
		return fm.High
	}
	if fm.Medium != "" {
		return fm.Medium
	}
	return fm.Low
}
