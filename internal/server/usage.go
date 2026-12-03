package server

import (
	"billioncontext/internal/jsonkit"
	"fmt"
	"strings"
	"sync"

	"billioncontext/internal/storage"
)

// tokenUsage is one normalized provider usage sample.
type tokenUsage struct {
	Input      int64
	Cached     int64
	Output     int64
	Seen       bool
	CachedSeen bool
}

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
	c.values.Requests++
	c.values.InputTokens += usage.Input
	c.values.CachedTokens += usage.Cached
	c.values.OutputTokens += usage.Output
}

func (c *statsCounters) noteFold(compressedTokens int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.values.Folds++
	c.values.CompressedTokens += int64(compressedTokens)
}

func cacheHitPct(input, cached int64) float64 {
	if input <= 0 {
		return 0
	}
	return float64(int64(float64(cached)/float64(input)*1000+0.5)) / 10
}

// cacheToolReport renders the acp_cache ledger. The proxy keeps aggregate
// counters rather than a per-request ledger, so full mode augments the same
// totals with fold economics instead of inventing per-request splits.
func (s *Server) cacheToolReport(detail string) string {
	st := s.stats.snapshot()
	var b strings.Builder
	fmt.Fprintf(&b, "Prompt-cache ledger (proxy aggregate, all wires)\n\n")
	fmt.Fprintf(&b, "requests: %d\n", st.Requests)
	fmt.Fprintf(&b, "input tokens: %d\n", st.InputTokens)
	fmt.Fprintf(&b, "cached input tokens: %d\n", st.CachedTokens)
	fmt.Fprintf(&b, "uncached input tokens: %d\n", st.InputTokens-st.CachedTokens)
	fmt.Fprintf(&b, "output tokens: %d\n", st.OutputTokens)
	fmt.Fprintf(&b, "overall hit rate: %.2f%%\n", cacheHitPct(st.InputTokens, st.CachedTokens))
	fmt.Fprintf(&b, "folds: %d\n", st.Folds)
	fmt.Fprintf(&b, "compressed tokens: %d\n", st.CompressedTokens)
	if strings.EqualFold(strings.TrimSpace(detail), "full") {
		fmt.Fprintf(&b, "\nPer-request ledger is not retained by the Go proxy; the counters above are process aggregates.\n")
	}
	return b.String()
}

func (s *Server) recordUsage(wire string, raw jsonkit.RawMessage) {
	s.stats.observe(parseWireUsage(wire, raw))
	s.markStatsDirty()
}

// recordFold counts one successful compression and schedules a stats flush.
func (s *Server) recordFold(compressedTokens int) {
	s.stats.noteFold(compressedTokens)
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
	return value, true
}

func usageFromAnthropic(raw jsonkit.RawMessage) tokenUsage {
	m := decodeUsageMap(raw)
	input, inputOK := usageInt(m, "input_tokens")
	cached, cachedOK := usageInt(m, "cache_read_input_tokens")
	created, createdOK := usageInt(m, "cache_creation_input_tokens")
	output, outputOK := usageInt(m, "output_tokens")
	return tokenUsage{
		Input:      input + cached + created,
		Cached:     cached + created,
		Output:     output,
		Seen:       inputOK || cachedOK || createdOK || outputOK,
		CachedSeen: cachedOK || createdOK,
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
	return tokenUsage{Input: prompt, Cached: cached, Output: completion, Seen: promptOK || completionOK || cachedOK, CachedSeen: cachedOK}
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
	return tokenUsage{Input: input, Cached: cached, Output: output, Seen: inputOK || outputOK || cachedOK, CachedSeen: cachedOK}
}

func usageFromGoogle(raw jsonkit.RawMessage) tokenUsage {
	m := decodeUsageMap(raw)
	prompt, promptOK := usageInt(m, "promptTokenCount")
	cached, cachedOK := usageInt(m, "cachedContentTokenCount")
	output, outputOK := usageInt(m, "candidatesTokenCount")
	return tokenUsage{Input: prompt, Cached: cached, Output: output, Seen: promptOK || outputOK || cachedOK, CachedSeen: cachedOK}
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
