package server

import (
	"billioncontext/internal/jsonkit"
	"strings"
	"sync"

	"billioncontext/internal/storage"
)

// tokenUsage is one normalized protocol-reported usage sample. Only values the
// upstream protocol actually reports are recorded: Cached + Uncached is the
// total input, Output is the total output, and no local token estimate is
// maintained.
type tokenUsage struct {
	Cached   int64
	Uncached int64
	Output   int64
	Seen     bool
}

func (u tokenUsage) totalInput() int64 { return u.Cached + u.Uncached }

// statsCounters holds process-wide counters. They survive restarts through the
// single-row stats table; no per-session state is kept.
type statsCounters struct {
	mu     sync.Mutex
	values storage.Stats
}

func newStatsCounters(initial storage.Stats) *statsCounters {
	return &statsCounters{values: initial}
}

func (c *statsCounters) snapshot() storage.Stats {
	if c == nil {
		return storage.Stats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.values
}

func (c *statsCounters) observe(usage tokenUsage) {
	if c == nil || !usage.Seen {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.values.InputTokens += usage.totalInput()
	c.values.CachedTokens += usage.Cached
	c.values.OutputTokens += usage.Output
}

// cacheHitPct computes the cached-input share of total input. InputTokens is
// the protocol-reported total input (cached + uncached); a zero input has no
// hit rate.
func cacheHitPct(input, cached int64) float64 {
	if input <= 0 {
		return 0
	}
	return float64(int64(float64(cached)/float64(input)*1000+0.5)) / 10
}

func (s *Server) recordUsage(wire string, raw jsonkit.RawMessage) {
	s.stats.observe(parseWireUsage(wire, raw))
	s.markStatsDirty()
}

func decodeUsageMap(raw jsonkit.RawMessage) map[string]jsonkit.RawMessage {
	var out map[string]jsonkit.RawMessage
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	_ = jsonkit.Unmarshal(raw, &out)
	return out
}

func usageInt(m map[string]jsonkit.RawMessage, key string) (int64, bool) {
	raw, ok := m[key]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var value int64
	if err := jsonkit.Unmarshal(raw, &value); err != nil {
		var floatValue float64
		if err := jsonkit.Unmarshal(raw, &floatValue); err != nil {
			return 0, false
		}
		value = int64(floatValue)
	}
	if value < 0 {
		return 0, false
	}
	return value, true
}

// splitCachedInput separates a protocol-reported total input and its cached
// subset into cached and uncached input. A missing total falls back to the
// cached subset so a partial usage block never produces negative input.
func splitCachedInput(total int64, totalOK bool, cached int64, cachedOK bool) (int64, int64) {
	if !totalOK {
		if cachedOK {
			total = cached
		}
	}
	if cached > total {
		cached = total
	}
	return cached, total - cached
}

func usageFromAnthropic(raw jsonkit.RawMessage) tokenUsage {
	m := decodeUsageMap(raw)
	input, inputOK := usageInt(m, "input_tokens")
	cached, cachedOK := usageInt(m, "cache_read_input_tokens")
	created, createdOK := usageInt(m, "cache_creation_input_tokens")
	output, outputOK := usageInt(m, "output_tokens")
	// Anthropic reports uncached input_tokens, cache_creation_input_tokens and
	// cache_read_input_tokens separately; only cache_read is a cache hit.
	uncached := input + created
	return tokenUsage{
		Cached:   cached,
		Uncached: uncached,
		Output:   output,
		Seen:     inputOK || cachedOK || createdOK || outputOK,
	}
}

func usageFromOpenAI(raw jsonkit.RawMessage) tokenUsage {
	m := decodeUsageMap(raw)
	prompt, promptOK := usageInt(m, "prompt_tokens")
	cached := int64(0)
	cachedOK := false
	if details := decodeUsageMap(m["prompt_tokens_details"]); details != nil {
		cached, cachedOK = usageInt(details, "cached_tokens")
	}
	completion, completionOK := usageInt(m, "completion_tokens")
	cached, uncached := splitCachedInput(prompt, promptOK, cached, cachedOK)
	return tokenUsage{Cached: cached, Uncached: uncached, Output: completion, Seen: promptOK || completionOK || cachedOK}
}

func usageFromResponses(raw jsonkit.RawMessage) tokenUsage {
	m := decodeUsageMap(raw)
	input, inputOK := usageInt(m, "input_tokens")
	cached := int64(0)
	cachedOK := false
	if details := decodeUsageMap(m["input_tokens_details"]); details != nil {
		cached, cachedOK = usageInt(details, "cached_tokens")
	}
	output, outputOK := usageInt(m, "output_tokens")
	cached, uncached := splitCachedInput(input, inputOK, cached, cachedOK)
	return tokenUsage{Cached: cached, Uncached: uncached, Output: output, Seen: inputOK || outputOK || cachedOK}
}

func usageFromGoogle(raw jsonkit.RawMessage) tokenUsage {
	m := decodeUsageMap(raw)
	prompt, promptOK := usageInt(m, "promptTokenCount")
	cached, cachedOK := usageInt(m, "cachedContentTokenCount")
	candidates, candidatesOK := usageInt(m, "candidatesTokenCount")
	thoughts, thoughtsOK := usageInt(m, "thoughtsTokenCount")
	cached, uncached := splitCachedInput(prompt, promptOK, cached, cachedOK)
	output := candidates
	if thoughtsOK {
		output += thoughts
	}
	return tokenUsage{Cached: cached, Uncached: uncached, Output: output, Seen: promptOK || candidatesOK || thoughtsOK || cachedOK}
}

func parseWireUsage(wire string, raw jsonkit.RawMessage) tokenUsage {
	switch strings.ToLower(wire) {
	case "anthropic":
		return usageFromAnthropic(raw)
	case "openai":
		return usageFromOpenAI(raw)
	case "responses":
		return usageFromResponses(raw)
	case "google":
		return usageFromGoogle(raw)
	default:
		return tokenUsage{}
	}
}
