package server

import (
	"testing"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/storage"
)

func TestParseWireUsageProtocolFields(t *testing.T) {
	cases := []struct {
		name     string
		wire     string
		raw      string
		cached   int64
		uncached int64
		output   int64
		seen     bool
	}{
		{
			name:   "anthropic",
			wire:   "anthropic",
			raw:    `{"input_tokens":100,"cache_read_input_tokens":50,"cache_creation_input_tokens":25,"output_tokens":10}`,
			cached: 50, uncached: 125, output: 10, seen: true,
		},
		{
			name:   "openai",
			wire:   "openai",
			raw:    `{"prompt_tokens":200,"prompt_tokens_details":{"cached_tokens":80},"completion_tokens":20}`,
			cached: 80, uncached: 120, output: 20, seen: true,
		},
		{
			name:   "responses",
			wire:   "responses",
			raw:    `{"input_tokens":300,"input_tokens_details":{"cached_tokens":120},"output_tokens":30}`,
			cached: 120, uncached: 180, output: 30, seen: true,
		},
		{
			name:   "google",
			wire:   "google",
			raw:    `{"promptTokenCount":300,"cachedContentTokenCount":100,"candidatesTokenCount":40,"thoughtsTokenCount":5}`,
			cached: 100, uncached: 200, output: 45, seen: true,
		},
		{
			name:   "openai cached-only fallback",
			wire:   "openai",
			raw:    `{"prompt_tokens_details":{"cached_tokens":50},"completion_tokens":5}`,
			cached: 50, uncached: 0, output: 5, seen: true,
		},
		{
			name:   "openai cached clamped to total",
			wire:   "openai",
			raw:    `{"prompt_tokens":40,"prompt_tokens_details":{"cached_tokens":60},"completion_tokens":1}`,
			cached: 40, uncached: 0, output: 1, seen: true,
		},
		{
			name: "unknown wire",
			wire: "other",
			raw:  `{"input_tokens":10}`,
			seen: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseWireUsage(tc.wire, jsonkit.RawMessage(tc.raw))
			if got.Cached != tc.cached || got.Uncached != tc.uncached || got.Output != tc.output || got.Seen != tc.seen {
				t.Fatalf("usage = %#v, want cached=%d uncached=%d output=%d seen=%v", got, tc.cached, tc.uncached, tc.output, tc.seen)
			}
			if got.totalInput() != tc.cached+tc.uncached {
				t.Fatalf("totalInput = %d", got.totalInput())
			}
		})
	}
}

func TestStatsCountersAccumulateReportedUsage(t *testing.T) {
	s := &Server{stats: newStatsCounters(storage.Stats{})}
	s.recordUsage("anthropic", jsonkit.RawMessage(`{"input_tokens":100,"cache_read_input_tokens":50,"cache_creation_input_tokens":25,"output_tokens":10}`))
	s.recordUsage("openai", jsonkit.RawMessage(`{"prompt_tokens":200,"prompt_tokens_details":{"cached_tokens":80},"completion_tokens":20}`))
	got := s.stats.snapshot()
	if got.InputTokens != 175+200 || got.CachedTokens != 50+80 || got.OutputTokens != 10+20 {
		t.Fatalf("stats = %#v", got)
	}
	if got.UncachedTokens() != 125+120 {
		t.Fatalf("uncached = %d", got.UncachedTokens())
	}
	if hit := cacheHitPct(got.InputTokens, got.CachedTokens); hit < 34.6 || hit > 34.7 {
		t.Fatalf("hit rate = %v", hit)
	}
}

func TestCacheHitPct(t *testing.T) {
	if got := cacheHitPct(0, 10); got != 0 {
		t.Fatalf("zero input hit = %v", got)
	}
	if got := cacheHitPct(200, 80); got != 40 {
		t.Fatalf("hit = %v", got)
	}
	if got := cacheHitPct(175, 50); got != 28.6 {
		t.Fatalf("rounded hit = %v", got)
	}
}
