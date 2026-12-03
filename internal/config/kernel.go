package config

import (
	"billioncontext/internal/jsonkit"

	"billioncontext/internal/core"
)

// KernelConfig builds the summary compressor configuration. The override
// document is the optional compress section of the config file.
func KernelConfig(modelContextLimit int, overrides []byte) (core.Config, error) {
	cfg := core.DefaultConfig(modelContextLimit)
	if len(overrides) == 0 {
		return cfg, nil
	}
	var raw struct {
		PreserveRecentMessages *int `json:"preserveRecentMessages"`
		PreserveRecentTokens   *int `json:"preserveRecentTokens"`
		MinSummaryLength       *int `json:"minSummaryLength"`
		MaxSummaryLength       *int `json:"maxSummaryLength"`
	}
	if err := jsonkit.Unmarshal(overrides, &raw); err != nil {
		return core.Config{}, err
	}
	if raw.PreserveRecentMessages != nil && *raw.PreserveRecentMessages > 0 {
		cfg.PreserveRecentMessages = *raw.PreserveRecentMessages
	}
	if raw.PreserveRecentTokens != nil && *raw.PreserveRecentTokens > 0 {
		cfg.PreserveRecentTokens = *raw.PreserveRecentTokens
	}
	if raw.MinSummaryLength != nil {
		cfg.MinSummaryLength = *raw.MinSummaryLength
	}
	if raw.MaxSummaryLength != nil {
		cfg.MaxSummaryLength = *raw.MaxSummaryLength
	}
	return cfg, nil
}
