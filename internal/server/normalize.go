package server

import (
	"billioncontext/internal/core"
	"billioncontext/internal/imgtokens"
	"billioncontext/internal/tokenize"
	"billioncontext/internal/unit"
)

// countMessageTokens counts the rendered text plus any thinking tokens.
func countMessageTokens(message core.CoreMessage) int {
	text := message.ACPPrefix + message.TextBody()
	tokens := tokenize.CachedCountTokens(text)
	if message.ThinkingTokens != nil {
		tokens += *message.ThinkingTokens
	}
	return tokens
}

// unitMessageTokens estimates one source message while the inbound request is
// parsed: rendered text, thinking and any inline image. The result is cached
// once per unit and never recomputed during later re-renders.
func unitMessageTokens(message core.CoreMessage, billing string, imageCap int) int {
	if len(message.ContentParts) > 0 {
		tokens := 0
		for _, part := range message.ContentParts {
			switch part.Kind {
			case core.ContentPartText:
				tokens += tokenize.CachedCountTokens(part.Text)
			case core.ContentPartImage:
				tokens += imgtokens.ImagePartCost(part.ImageWidth, part.ImageHeight, part.ImageEncodedLen, billing, imageCap)
			}
		}
		return tokens
	}
	tokens := countMessageTokens(message)
	if message.ImageBase64 != "" {
		tokens += imgtokens.ImageCost(message.ImageBase64, message.ImageWidth, message.ImageHeight, billing, imageCap)
	}
	return tokens
}

// unitTokensForSource computes one cached token count per unit. Each visible
// source message is estimated exactly once here.
func unitTokensForSource(source []core.CoreMessage, table unit.Table, billing string, imageCap int) []int {
	tokens := make([]int, table.Len())
	for unitIndex := 0; unitIndex < table.Len(); unitIndex++ {
		for _, at := range table.Messages(unitIndex) {
			if at < 0 || at >= len(source) {
				continue
			}
			tokens[unitIndex] += unitMessageTokens(source[at], billing, imageCap)
		}
	}
	return tokens
}
