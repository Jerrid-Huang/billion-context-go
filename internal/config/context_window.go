package config

import "regexp"

const FallbackEffectiveWindowFloor = 100000

type contextLimitRule struct {
	match *regexp.Regexp
	limit int
}

var contextLimitTable = []contextLimitRule{
	{regexp.MustCompile(`(?i)^claude-`), 200000},
	{regexp.MustCompile(`(?i)^gpt-5`), 400000},
	{regexp.MustCompile(`(?i)^gpt-4\.1`), 1000000},
	{regexp.MustCompile(`(?i)^gpt-4o`), 128000},
	{regexp.MustCompile(`(?i)^gpt-4-turbo`), 128000},
	{regexp.MustCompile(`(?i)^o[13]-`), 200000},
	{regexp.MustCompile(`(?i)^gemini-3`), 1048576},
	{regexp.MustCompile(`(?i)^gemini-2\.5`), 1000000},
	{regexp.MustCompile(`(?i)^gemini-1\.5`), 1000000},
	{regexp.MustCompile(`(?i)^glm-4\.6`), 128000},
	{regexp.MustCompile(`(?i)^glm-5`), 1000000},
	{regexp.MustCompile(`(?i)^glm-`), 200000},
	{regexp.MustCompile(`(?i)^deepseek-(r1|v3|ocr)`), 128000},
	{regexp.MustCompile(`(?i)^deepseek`), 1000000},
	{regexp.MustCompile(`(?i)^minimax`), 204800},
	{regexp.MustCompile(`(?i)^qwen`), 200000},
	{regexp.MustCompile(`(?i)^kimi`), 200000},
	{regexp.MustCompile(`(?i)^llama-`), 200000},
}

// modelRoots mirrors src/config.ts:730-746. The bare basename is the primary
// family signal; each root also contributes its tail after the LAST colon,
// tested strictly after the un-stripped root. The full id stays as fallback
// for ids whose tail carries no family signal but whose provider segment
// does ("qwen/qwq-32b").
func modelRoots(model string) []string {
	roots := make([]string, 0, 4)
	push := func(root string) {
		if root == "" {
			return
		}
		for _, existing := range roots {
			if existing == root {
				return
			}
		}
		roots = append(roots, root)
	}
	colonTail := func(root string) string {
		colon := -1
		for i := len(root) - 1; i >= 0; i-- {
			if root[i] == ':' {
				colon = i
				break
			}
		}
		if colon >= 0 && colon < len(root)-1 {
			return root[colon+1:]
		}
		return ""
	}
	slash := -1
	for i := len(model) - 1; i >= 0; i-- {
		if model[i] == '/' {
			slash = i
			break
		}
	}
	basename := model
	if slash > 0 && slash < len(model)-1 {
		basename = model[slash+1:]
	}
	push(basename)
	push(colonTail(basename))
	if basename != model {
		push(model)
		push(colonTail(model))
	}
	return roots
}

// LookupContextLimit resolves the built-in window for a model id (src/config.ts:750).
// Zero means no family rule matched; the caller falls back to its default.
func LookupContextLimit(model string) int {
	model = trimSpaceASCII(model)
	if model == "" {
		return 0
	}
	for _, root := range modelRoots(model) {
		for _, entry := range contextLimitTable {
			if entry.match.MatchString(root) {
				return entry.limit
			}
		}
	}
	return 0
}

func trimSpaceASCII(s string) string {
	start := 0
	for start < len(s) && isASCIISpace(s[start]) {
		start++
	}
	end := len(s)
	for end > start && isASCIISpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
